//go:build windows

package gpu

import (
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
	"unsafe"
)

const (
	// TotalSRVHeapSlots utilise la capacité standard D3D12 Tier 2/3 (1 000 000 descripteurs)
	// pour supporter 1:1 le heap Bindless complet de GTA VI (slots 0..949 999, ex. 338 092 / 643 030).
	TotalSRVHeapSlots  uint32 = 1000000
	BindlessMaxSlots   uint32 = 930000
	DefaultNullSRVSlot uint32 = 970000
	FirstCacheSRVSlot  uint32 = 970001

	bindlessBufCap uint64 = 512 << 20 // 512 MiB ring buffer UPLOAD persistant pour CBV/Buffer SRV bindless
)

type bindlessTableReq struct {
	baseDesc uintptr
	hostSlot uint32
	count    uint32
}

type bindlessBufKey struct {
	va  uint64
	len uint32
}

type bindlessBufVal struct {
	off  uint64
	hash uint64
}

var (
	bindlessTouchMu       sync.Mutex
	bindlessMainBase      uintptr
	bindlessMainCount     uint32
	bindlessTableMap      = make(map[uintptr]uint32, 4096)
	bindlessPageToVA      = make(map[uint32]uintptr, 4096)
	bindlessPendingSet    = make(map[uint32]struct{}, 4096)
	bindlessNextDynSlot   uint32 = 524288 // Slots 0..524287 = miroir direct 1:1 des textures matériaux/UI ; 524288..929999 = tables dynamiques
	bindlessPendingTables []bindlessTableReq
	uavPagesMu            sync.RWMutex
	uavWrittenPages       = make(map[uint64]bool, 4096)
)

// MarkHostUAVPages enregistre les pages 64 KiB réellement ciblées par un UAV (Compute/RootUAV)
// afin que seuls les buffers écrits sur GPU soient lus depuis PagePoolBuf via SRV2.
func MarkHostUAVPages(va, size uint64) {
	if va < 0x10000 || va >= 0x10000000000 {
		return
	}
	if size == 0 {
		size = 65536
	}
	if size > (4 << 20) {
		size = 4 << 20
	}
	startP := va >> 16
	endP := (va + size - 1) >> 16
	uavPagesMu.Lock()
	for p := startP; p <= endP; p++ {
		uavWrittenPages[p] = true
	}
	uavPagesMu.Unlock()
}

func isHostUAVPage(va uint64) bool {
	uavPagesMu.RLock()
	ok := uavWrittenPages[va>>16]
	uavPagesMu.RUnlock()
	return ok
}

// GuestDescVAForHostSlot retourne l'adresse invitée d'un descripteur à partir de son slot hôte (pour diagnostic).
func GuestDescVAForHostSlot(slot uint32) uint64 {
	bindlessTouchMu.Lock()
	defer bindlessTouchMu.Unlock()
	if bindlessMainBase != 0 && slot < bindlessMainCount {
		return uint64(bindlessMainBase) + uint64(slot)*32
	}
	pageBase := (slot / 2048) * 2048
	if pva, ok := bindlessPageToVA[pageBase]; ok {
		return uint64(pva) + uint64(slot-pageBase)*32
	}
	return 0
}

// PendingBindlessCount retourne le nombre de tables Bindless encore en attente de miroir.
func PendingBindlessCount() int {
	bindlessTouchMu.Lock()
	n := len(bindlessPendingTables)
	bindlessTouchMu.Unlock()
	return n
}

// AllocHostBindlessTable alloue un slot hôte 1:1 contigu (pour le heap principal) ou aligné par page
// de 64 KiB (2 048 descripteurs/page) pour n'importe quelle table de descripteurs invitée.
// Retourne l'offset en octets (hostSlot << 5) à injecter dans UserData[udOff].
func AllocHostBindlessTable(baseDesc uintptr, count uint32) uint32 {
	if baseDesc < 0x10000 || count == 0 {
		return 0
	}
	if count > 256 {
		count = 256
	}
	bindlessTouchMu.Lock()
	var slot uint32
	// Mapping 1:1 contigu si baseDesc appartient au grand DescriptorHeap shader-visible principal :
	// garantit que tous les offsets élevés (ex: Table0 + 0xAC0 / + 0xB20) restent contigus sans coupure 64 KiB !
	if bindlessMainBase != 0 && baseDesc >= bindlessMainBase {
		relSlot := uint64(baseDesc-bindlessMainBase) >> 5
		if relSlot < uint64(bindlessMainCount) && relSlot < uint64(BindlessMaxSlots) {
			slot = uint32(relSlot)
			if slot+count > BindlessMaxSlots {
				count = BindlessMaxSlots - slot
			}
			if _, queued := bindlessPendingSet[slot]; !queued && len(bindlessPendingTables) < 32768 {
				bindlessPendingSet[slot] = struct{}{}
				bindlessPendingTables = append(bindlessPendingTables, bindlessTableReq{
					baseDesc: baseDesc,
					hostSlot: slot,
					count:    count,
				})
			}
			bindlessTouchMu.Unlock()
			return slot << 5
		}
	}
	pageVA := baseDesc &^ 0xFFFF
	slotInPage := uint32((baseDesc & 0xFFFF) >> 5)
	if slotInPage+count > 2048 {
		count = 2048 - slotInPage
	}
	pageBaseSlot, ok := bindlessTableMap[pageVA]
	if !ok {
		if bindlessNextDynSlot+2048 >= BindlessMaxSlots {
			// Recyclage propre si plus de 460 pages 64 KiB (940 000 descripteurs) utilisées
			clear(bindlessTableMap)
			clear(bindlessPageToVA)
			clear(bindlessPendingSet)
			bindlessNextDynSlot = 524288
		}
		pageBaseSlot = bindlessNextDynSlot
		bindlessNextDynSlot += 2048
		bindlessTableMap[pageVA] = pageBaseSlot
		bindlessPageToVA[pageBaseSlot] = pageVA
	}
	slot = pageBaseSlot + slotInPage
	if _, queued := bindlessPendingSet[slot]; !queued && len(bindlessPendingTables) < 32768 {
		bindlessPendingSet[slot] = struct{}{}
		bindlessPendingTables = append(bindlessPendingTables, bindlessTableReq{
			baseDesc: baseDesc,
			hostSlot: slot,
			count:    count,
		})
	}
	bindlessTouchMu.Unlock()
	return slot << 5
}

type d3d12BufferSRVDesc struct {
	Format                  uint32
	ViewDimension           uint32 // 1 = D3D12_SRV_DIMENSION_BUFFER
	Shader4ComponentMapping uint32 // 0x1688
	_pad                    uint32
	FirstElement            uint64
	NumElements             uint32
	StructureByteStride     uint32
	Flags                   uint32 // 1 = D3D12_BUFFER_SRV_FLAG_RAW
	_padTail                uint32
}

type d3d12BufferUAVDesc struct {
	Format               uint32
	ViewDimension        uint32 // 1 = D3D12_UAV_DIMENSION_BUFFER
	FirstElement         uint64
	NumElements          uint32
	StructureByteStride  uint32
	CounterOffsetInBytes uint64
	Flags                uint32 // 1 = D3D12_BUFFER_UAV_FLAG_RAW
	_padTail             uint32
}

// SyncHostBindlessHeap synchronise les descripteurs modifiés du heap shader-visible invité
// (CBV/SRV/UAV posés par Create*View ou copiés par memcpy CPU brut ~40k/trame) vers les slots
// 0..49151 du SRVHeap hôte SM 6.6 Bindless.
func SyncHostBindlessHeap(guestHeapBase uintptr, numDescs uint32, isReadable func(uintptr, uint64) bool) {
	hostMu.Lock()
	h := hostInstance
	hostMu.Unlock()
	if h == nil || !h.Ready || guestHeapBase < 0x10000 || numDescs == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.syncBindlessHeapLocked(guestHeapBase, numDescs, isReadable)
}

func (h *HostD3D12) initBindlessMirror() {
	if h.Device == 0 || h.SRVHeap == 0 {
		return
	}
	h.BindlessBuf, h.BindlessBufPtr, h.BindlessBufGPU = h.createUploadBuffer(bindlessBufCap)
	h.BindlessHashes = make([]uint64, BindlessMaxSlots)
	if h.BindlessBuf != 0 {
		slog.Info("Host D3D12 Miroir Bindless SM 6.6 initialisé",
			"slots", BindlessMaxSlots,
			"uploadMiB", bindlessBufCap>>20,
			"nullSlot", DefaultNullSRVSlot)
	}
}

func (h *HostD3D12) syncBindlessHeapLocked(guestHeapBase uintptr, numDescs uint32, isReadable func(uintptr, uint64) bool) {
	if os.Getenv("ASTRAL_3D_WORLD") != "1" {
		return
	}
	if h.Device == 0 || h.SRVHeap == 0 || h.SRVCPUStart == 0 || h.SRVStride == 0 || h.BindlessBuf == 0 || h.BindlessBufPtr == 0 {
		return
	}
	if numDescs > BindlessMaxSlots {
		numDescs = BindlessMaxSlots
	}
	if len(h.BindlessHashes) < int(numDescs) {
		h.BindlessHashes = make([]uint64, BindlessMaxSlots)
	}
	if isReadable == nil || !isReadable(guestHeapBase, 32) {
		return
	}
	if guestHeapBase >= 0x10000 {
		h.PrimaryBindlessHeapBase = uint64(guestHeapBase)
	}

	// Vérification unique de lisibilité du heap (évite des centaines de VirtualQuery par trame)
	heapBytes := uint64(numDescs) * 32
	if h.bindlessValidBase != guestHeapBase || h.bindlessValidBytes < heapBytes {
		if !isReadable(guestHeapBase, heapBytes) {
			return
		}
		h.bindlessValidBase = guestHeapBase
		h.bindlessValidBytes = heapBytes
		bindlessTouchMu.Lock()
		// Conserve bindlessMainCount <= 4096 pour AllocHostBindlessTable (mapping dynamique pageVA sûr),
		// tandis que la fenêtre glissante scanne les 524 288 slots 1:1 des textures matériaux/UI sans collision !
		mc := numDescs
		if mc > 4096 {
			mc = 4096
		}
		if mc > bindlessMainCount {
			bindlessMainBase = guestHeapBase
			bindlessMainCount = mc
		}
		bindlessTouchMu.Unlock()
	}

	// Ne réinitialiser l'anneau UPLOAD bindless QUE lorsqu'il approche de sa capacité (64 MiB),
	// en invalidant alors BindlessHashes pour ré-uploader proprement les buffers actifs.
	// Réinitialiser à 0 à chaque trame écrasait les données des buffers déjà miroités !
	if h.bindlessUploadOff > bindlessBufCap-(4<<20) {
		h.bindlessUploadOff = 0
		clear(h.BindlessHashes)
		clear(h.BindlessBufCache)
	}
	if h.BindlessBufCache == nil {
		h.BindlessBufCache = make(map[bindlessBufKey]bindlessBufVal, 1024)
	}
	bufSlice := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.BindlessBufPtr))), bindlessBufCap)
	pageValidCache := make(map[uint64]bool, 64)
	checkReadableCached := func(va uint64, sz uint32) bool {
		p0 := va >> 16
		p1 := (va + uint64(sz) - 1) >> 16
		for p := p0; p <= p1; p++ {
			ok, seen := pageValidCache[p]
			if !seen {
				ok = isReadable(uintptr(p<<16), 65536)
				pageValidCache[p] = ok
			}
			if !ok {
				return false
			}
		}
		return true
	}

	tStart := time.Now()
	var mirroredBuf, mirroredTex, mirroredUAV, dirtyCount, texUploadedCount uint32
	const maxUpdatesPerFrame = 65536

	writeRawBufferSRV := func(slot uint32, guestVA uint64, byteLen uint32) bool {
		if guestVA < 0x10000 || guestVA >= 0x800000000000 || byteLen == 0 {
			return false
		}
		if byteLen < 16 {
			byteLen = 16
		}
		if byteLen > (512 << 10) {
			byteLen = 512 << 10
		}
		byteLen = (byteLen + 15) &^ 15
		key := bindlessBufKey{va: guestVA, len: byteLen}
		entry, cached := h.BindlessBufCache[key]
		off := entry.off
		if !cached {
			off = (h.bindlessUploadOff + 15) &^ 15
			if off+uint64(byteLen) > bindlessBufCap {
				return false
			}
			nRead := safeReadGuestPage(guestVA, bufSlice[off:off+uint64(byteLen)])
			if nRead == 0 {
				return false
			}
			if nRead < uint64(byteLen) {
				clear(bufSlice[off+nRead : off+uint64(byteLen)])
			}
			h.bindlessUploadOff = off + uint64(byteLen)
			h.BindlessBufCache[key] = bindlessBufVal{off: off, hash: fastBufSampleHash(bufSlice[off : off+nRead])}
		} else if byteLen <= 65536 {
			var tmp [65536]byte
			nRead := safeReadGuestPage(guestVA, tmp[:byteLen])
			if nRead > 0 {
				hv := fastBufSampleHash(tmp[:nRead])
				if hv != entry.hash {
					copy(bufSlice[off:off+nRead], tmp[:nRead])
					if nRead < uint64(byteLen) {
						clear(bufSlice[off+nRead : off+uint64(byteLen)])
					}
					entry.hash = hv
					h.BindlessBufCache[key] = entry
				}
			}
		}

		srv := d3d12BufferSRVDesc{
			Format:                  39,     // DXGI_FORMAT_R32_TYPELESS (requis pour FLAG_RAW)
			ViewDimension:           1,      // D3D12_SRV_DIMENSION_BUFFER
			Shader4ComponentMapping: 0x1688, // DEFAULT
			FirstElement:            off / 4,
			NumElements:             byteLen / 4,
			Flags:                   1, // D3D12_BUFFER_SRV_FLAG_RAW (ByteAddressBuffer)
		}
		cpuH := h.SRVCPUStart + uintptr(slot)*h.SRVStride
		_ = comCall(h.Device, 18, h.BindlessBuf, uintptr(unsafe.Pointer(&srv)), cpuH)
		return true
	}

	writeTex2DSRV := func(slot uint32, guestVA uint64) bool {
		if guestVA == 0 {
			return false
		}
		var res uintptr
		var fmtID uint32 = 28
		if rt, ok := h.RTCache[guestVA]; ok && rt != nil && rt.res != 0 {
			res = rt.res
			fmtID = 10 // DXGI_FORMAT_R16G16B16A16_FLOAT
		} else if de, ok := h.DepthByVA[guestVA]; ok && de != nil && de.res != 0 {
			res = de.res
			fmtID = 41 // DXGI_FORMAT_R32_FLOAT (vue SRV sur DepthTex R32_TYPELESS pour Deferred Lighting!)
		} else if tx, ok := h.TexCache[guestVA]; ok && tx != nil && tx.res != 0 {
			res = tx.res
			fmtID = tx.format
		}
		if res == 0 {
			return false
		}
		compMap := uint32(0x1688) // D3D12_DEFAULT_SHADER_4_COMPONENT_MAPPING (RGBA)
		switch fmtID {
		case 54, 56, 61: // R16_FLOAT / R16_UNORM / R8_UNORM (atlas glyphes Scaleform 1 canal -> RRRR)
			compMap = 0x1000
		case 49: // R8G8_UNORM -> RRRG
			compMap = 0x1200
		}
		srv := d3d12SRVDesc{
			Format:                  fmtID,
			ViewDimension:           4, // TEXTURE2D
			Shader4ComponentMapping: compMap,
			MipLevels:               1,
		}
		cpuH := h.SRVCPUStart + uintptr(slot)*h.SRVStride
		_ = comCall(h.Device, 18, res, uintptr(unsafe.Pointer(&srv)), cpuH)
		return true
	}

type d3d12Tex2DUAVDesc struct {
	Format        uint32
	ViewDimension uint32 // 4 = D3D12_UAV_DIMENSION_TEXTURE2D
	MipSlice      uint32
	PlaneSlice    uint32
}

	writeTex2DUAV := func(slot uint32, guestVA uint64) bool {
		if guestVA == 0 {
			return false
		}
		rt, ok := h.RTCache[guestVA]
		if !ok || rt == nil || rt.res == 0 {
			return false
		}
		rt.isUAV = true
		uav := d3d12Tex2DUAVDesc{
			Format:        10, // DXGI_FORMAT_R16G16B16A16_FLOAT
			ViewDimension: 4,  // D3D12_UAV_DIMENSION_TEXTURE2D
			MipSlice:      0,
			PlaneSlice:    0,
		}
		cpuH := h.SRVCPUStart + uintptr(slot)*h.SRVStride
		_ = comCall(h.Device, 19, rt.res, 0, uintptr(unsafe.Pointer(&uav)), cpuH)
		return true
	}

	writeRawUAV := func(slot uint32) bool {
		if h.ComputeUAVBuf == 0 {
			return false
		}
		uav := d3d12BufferUAVDesc{
			Format:        39, // DXGI_FORMAT_R32_TYPELESS (requis pour FLAG_RAW)
			ViewDimension: 1,  // D3D12_UAV_DIMENSION_BUFFER
			FirstElement:  0,
			NumElements:   (1 << 20) / 4, // 1 MiB ComputeUAVBuf
			Flags:         1,             // D3D12_BUFFER_UAV_FLAG_RAW
		}
		cpuH := h.SRVCPUStart + uintptr(slot)*h.SRVStride
		// ID3D12Device::CreateUnorderedAccessView (slot 19)
		_ = comCall(h.Device, 19, h.ComputeUAVBuf, 0, uintptr(unsafe.Pointer(&uav)), cpuH)
		return true
	}

	type deferredTexReq struct {
		slot uint32
		va   uint64
		w, h uint32
		fmt  uint32
		swz  uint32
		sz   uint64
		hash uint64
	}
	var deferredTex []deferredTexReq

	// 1. Draine les tables multi-heaps activement liées (SetGraphicsRootDescriptorTable / SetComputeRootDescriptorTable)
	// et les copie directement à leur slot hôte dédié (4096..949 999), quel que soit le heap invité d'origine !
	bindlessTouchMu.Lock()
	pendingTables := bindlessPendingTables
	bindlessPendingTables = nil
	clear(bindlessPendingSet)
	bindlessTouchMu.Unlock()

	setBindlessUAVVA := func(slot uint32, va uint64) {
		if h.BindlessUAVVAPtr == 0 || slot >= bindlessUAVVAMaxSlots {
			return
		}
		dst := unsafe.Slice((*uint64)(*(*unsafe.Pointer)(unsafe.Pointer(&h.BindlessUAVVAPtr))), bindlessUAVVAMaxSlots)
		dst[slot] = va
	}

	var unkSampleLogged int
	mirrorDescAt := func(slot uint32, p uintptr) {
		if slot >= BindlessMaxSlots || p < 0x10000 {
			return
		}
		if !checkReadableCached(uint64(p), 32) {
			return
		}
		q := unsafe.Slice((*uint64)(*(*unsafe.Pointer)(unsafe.Pointer(&p))), 4)
		if q[0] == 0 && q[1] == 0 && q[2] == 0 && q[3] == 0 {
			return
		}
		hash := q[0] ^ (q[1] * 0x9e3779b97f4a7c15) ^ (q[2] * 0xbf58476d1ce4e5b9) ^ (q[3] * 0x94d049bb133111eb)
		if hash == 0 {
			hash = 1
		}
		if h.BindlessHashes[slot] == hash {
			return
		}
		w := unsafe.Slice((*uint32)(*(*unsafe.Pointer)(unsafe.Pointer(&p))), 8)
		magic := w[0]
		setBindlessUAVVA(slot, 0)

		switch magic {
		case 0x43425631: // "CBV1" -> ByteAddressBuffer RAW SRV (CBV aligné 16 octets)
			va := q[1]
			sz := w[4]
			if sz == 0 {
				sz = 4096
			}
			if writeRawBufferSRV(slot, va, sz) {
				h.BindlessHashes[slot] = hash
				mirroredBuf++
				dirtyCount++
			}

		case 0x53525632: // "SRV2" (Buffer ou Texture2D)
			va := q[1]
			dim := w[6]
			if dim == 1 { // Buffer SRV
				sz := w[4]
				if sz == 0 {
					sz = 4096
				}
				if va >= 0x10000 && isHostUAVPage(va) {
					setBindlessUAVVA(slot, va)
				} else {
					setBindlessUAVVA(slot, 0)
				}
				if writeRawBufferSRV(slot, va, sz) {
					h.BindlessHashes[slot] = hash
					mirroredBuf++
					dirtyCount++
				}
			} else if dim == 2 || dim == 3 || dim == 4 { // Texture1D/2D SRV
				if writeTex2DSRV(slot, va) {
					h.BindlessHashes[slot] = hash
					mirroredTex++
					dirtyCount++
				} else if dim == 3 && len(deferredTex) < 64 && va >= 0x10000 && h.CmdAlloc != 0 && h.CmdList != 0 {
					// Diffère l'upload des nouvelles textures 2D APRÈS la boucle pendingTables pour ne JAMAIS
					// bloquer le miroir rapide des buffers/RTs des Mesh Shaders et Compute Shaders !
					tw, th, tfmt, tswz := w[4], w[5], w[1], w[7]&0xFFFF
					if tw >= 4 && tw <= 4096 && th >= 4 && th <= 4096 && tfmt != 0 {
						var byteSz uint64
						switch tfmt {
						case 70, 71, 72, 79, 80, 81:
							byteSz = uint64((tw+3)/4) * uint64((th+3)/4) * 8
						case 73, 74, 75, 76, 77, 78, 82, 83, 84, 94, 95, 96, 97, 98, 99:
							byteSz = uint64((tw+3)/4) * uint64((th+3)/4) * 16
						case 60, 61, 62, 63, 64, 65:
							byteSz = uint64(tw) * uint64(th)
						case 48, 49, 50, 51, 52, 53, 54, 56, 57:
							byteSz = uint64(tw) * uint64(th) * 2
						case 27, 28, 29, 30, 31, 32, 87, 91:
							byteSz = uint64(tw) * uint64(th) * 4
						case 10, 11, 12, 13, 14:
							byteSz = uint64(tw) * uint64(th) * 8
						}
						if byteSz > 0 && byteSz <= (36<<20) && checkReadableCached(va, uint32(byteSz)) {
							deferredTex = append(deferredTex, deferredTexReq{
								slot: slot, va: va, w: tw, h: th, fmt: tfmt, swz: tswz, sz: byteSz, hash: hash,
							})
						}
					}
				}
			}

		case 0x55415631: // "UAV1" -> Texture2D UAV si RT offscreen connu ou dim==3 (avec vraies dims w[2]x w[3]), Buffer SRV RAW si dim==1, sinon ComputeUAVBuf
			va := q[3]
			dim := w[1]
			tw, th := w[2], w[3]
			if (dim == 3 || h.RTCache[va] != nil) && va >= 0x10000 {
				if h.RTCache[va] == nil && len(h.RTCache) < 800 {
					_ = h.ensureHostRT(va, tw, th)
				}
				if writeTex2DUAV(slot, va) {
					h.BindlessHashes[slot] = hash
					mirroredUAV++
					dirtyCount++
					break
				}
			}
			if dim == 1 && va >= 0x10000 {
				// Enregistre TOUJOURS l'adresse virtuelle 64-bit dans la table latérale BindlessUAVVABuf (slot 990001)
				// et mappe les pages en priorité dans PagePoolBuf VRAM DEFAULT afin que les Compute Shaders
				// écrivent/atomiquent réellement en VRAM même si le miroir upload 512 MiB est plein !
				setBindlessUAVVA(slot, va)
				regSz := uint64(w[2])
				if regSz < 65536 {
					regSz = 262144
				} else if regSz > (1 << 20) {
					regSz = 1 << 20
				}
				MarkHostUAVPages(va, regSz)
				RegisterHostGPUBufferPriority(va, regSz)
				if writeRawBufferSRV(slot, va, 65536) {
					h.BindlessHashes[slot] = hash
					mirroredBuf++
					dirtyCount++
					break
				}
			}
			if writeRawUAV(slot) {
				if va == 0 {
					h.BindlessHashes[slot] = hash
				} else {
					h.BindlessHashes[slot] = hash ^ 1
				}
				mirroredUAV++
				dirtyCount++
			}

		default:
			typeHi4 := w[3] >> 28
			if typeHi4 >= 8 && (w[0]|w[1]) != 0 {
				va := (uint64(w[0]) | (uint64(w[1]&0xFF) << 32)) << 8
				if writeTex2DSRV(slot, va) {
					h.BindlessHashes[slot] = hash
					mirroredTex++
					dirtyCount++
				}
			} else if (w[3]>>30) == 0 && ((w[3]>>12)&0x7F) != 0 && (w[0]|w[1]) != 0 && w[2] > 0 {
				va := uint64(w[0]) | (uint64(w[1]&0xFFFF) << 32)
				stride := (w[1] >> 16) & 0x3FFF
				if va >= 0x10000000 && va < 0x800000000000 && stride <= 4096 {
					sz := w[2]
					if stride > 0 {
						if uint64(sz)*uint64(stride) > (4 << 20) {
							sz = 4 << 20
						} else {
							sz *= stride
						}
					}
					if writeRawBufferSRV(slot, va, sz) {
						setBindlessUAVVA(slot, va)
						if sz <= 262144 {
							RegisterHostGPUBufferPriority(va, uint64(sz))
						}
						mirroredBuf++
						dirtyCount++
					}
				}
				h.BindlessHashes[slot] = hash
			} else {
				h.BindlessHashes[slot] = hash
			}
		}
	}

	var tblLogCount int
	processedTables := 0
	// Parcours FIFO complet : grâce à h.BindlessBufCache persistant, les 1 300+ tables 3D
	// (Mesh Shaders en début de trame + Compute + HUD) se miroient toutes en < 2 ms !
	for _, tr := range pendingTables {
		if dirtyCount >= maxUpdatesPerFrame || time.Since(tStart) > 30*time.Millisecond {
			break
		}
		for s := uint32(0); s < tr.count && dirtyCount < maxUpdatesPerFrame; s++ {
			if len(pendingTables) >= 30 && !h.tableSampleLogged && tblLogCount < 8 {
				p := tr.baseDesc + uintptr(s)*32
				if checkReadableCached(uint64(p), 32) {
					w := unsafe.Slice((*uint32)(*(*unsafe.Pointer)(unsafe.Pointer(&p))), 8)
					if (w[0] | w[1] | w[2] | w[3]) != 0 {
						slog.Info("ASTRAL_BINDLESS_SAMPLE", "slot", tr.hostSlot+s, "s", s,
							"w0_3", fmt.Sprintf("%08X %08X %08X %08X", w[0], w[1], w[2], w[3]),
							"w4_7", fmt.Sprintf("%08X %08X %08X %08X", w[4], w[5], w[6], w[7]))
						tblLogCount++
					}
				}
			}
			mirrorDescAt(tr.hostSlot+s, tr.baseDesc+uintptr(s)*32)
		}
		processedTables++
	}
	// 2. Balayage du heap bindless principal (slots 0..4095 + fenêtre glissante 32 768 slots sur tout le heap)
	// AVANT l'upload deferredTex afin que toutes les textures matériaux ResourceDescriptorHeap[idx] soient uploadées !
	lowLimit := numDescs
	if lowLimit > 4096 {
		lowLimit = 4096
	}
	for slot := uint32(0); slot < lowLimit && dirtyCount < maxUpdatesPerFrame; slot++ {
		if slot&255 == 0 && slot > 0 && time.Since(tStart) > 20*time.Millisecond {
			break
		}
		mirrorDescAt(slot, guestHeapBase+uintptr(slot)*32)
	}
	scanLimit := numDescs
	if scanLimit > 524288 {
		scanLimit = 524288
	}
	if scanLimit > 4096 && time.Since(tStart) < 25*time.Millisecond {
		if h.bindlessScanCursor < 4096 || h.bindlessScanCursor >= scanLimit {
			h.bindlessScanCursor = 4096
		}
		const windowSize uint32 = 65536
		endSlot := h.bindlessScanCursor + windowSize
		if endSlot > scanLimit {
			endSlot = scanLimit
		}
		for slot := h.bindlessScanCursor; slot < endSlot && dirtyCount < maxUpdatesPerFrame; slot++ {
			if slot&511 == 0 && time.Since(tStart) > 25*time.Millisecond {
				endSlot = slot
				break
			}
			mirrorDescAt(slot, guestHeapBase+uintptr(slot)*32)
		}
		h.bindlessScanCursor = endSlot
		if h.bindlessScanCursor >= scanLimit {
			h.bindlessScanCursor = 4096
		}
	}

	// Upload différé des nouvelles textures 2D (max 32/trame) sur CommandList ouverte, après le miroir rapide des tables + heap principal
	if len(deferredTex) > 0 && time.Since(tStart) < 35*time.Millisecond {
		_ = comCall(h.CmdAlloc, 8)
		_ = comCall(h.CmdList, 10, h.CmdAlloc, 0)
		var texTmp []byte
		for _, dt := range deferredTex {
			if uint64(cap(texTmp)) < dt.sz {
				texTmp = make([]byte, dt.sz)
			}
			pix := texTmp[:dt.sz]
			if safeReadGuestPage(dt.va, pix) < dt.sz {
				continue
			}
			_ = h.ensureHostTexture(&HostTextureUpload{
				GuestVA:   dt.va,
				Width:     dt.w,
				Height:    dt.h,
				MipLevels: 1,
				Format:    dt.fmt,
				Swizzle:   dt.swz,
				Pixels:    pix,
			})
			if writeTex2DSRV(dt.slot, dt.va) {
				h.BindlessHashes[dt.slot] = dt.hash
				mirroredTex++
				dirtyCount++
			}
			texUploadedCount++
		}
	}
	if len(pendingTables) >= 200 && !h.bindless3DLogged {
		h.bindless3DLogged = true
		slog.Info("ASTRAL_BINDLESS_3D", "total", len(pendingTables), "processed", processedTables,
			"buf", mirroredBuf, "tex", mirroredTex, "uav", mirroredUAV, "unk", unkSampleLogged,
			"uploadMiB", h.bindlessUploadOff>>20, "ms", time.Since(tStart).Milliseconds())
	}
	if tblLogCount > 0 {
		h.tableSampleLogged = true
		slog.Info("ASTRAL_BINDLESS_STATS", "pendingTables", len(pendingTables), "processed", processedTables, "buf", mirroredBuf, "tex", mirroredTex, "uav", mirroredUAV, "uploadMiB", h.bindlessUploadOff>>20)
	}

	if texUploadedCount > 0 {
		_ = comCall(h.CmdList, 9) // Close
		lists := [1]uintptr{h.CmdList}
		_ = comCall(h.Queue, 10, 1, uintptr(unsafe.Pointer(&lists[0]))) // ExecuteCommandLists
		h.waitGPU()
	}

	if dirtyCount > 0 && !h.bindlessLogged {
		h.bindlessLogged = true
		slog.Info("Host D3D12 Miroir Bindless SM 6.6 actif (memcpy + CBV/SRV/UAV)",
			"heapBase", fmt.Sprintf("0x%X", guestHeapBase),
			"numDescs", numDescs,
			"bufSRVs", mirroredBuf,
			"texSRVs", mirroredTex,
			"uavs", mirroredUAV,
			"uploadKiB", h.bindlessUploadOff>>10)
	}
}
