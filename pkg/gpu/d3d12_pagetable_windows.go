//go:build windows

package gpu

import (
	"log/slog"
	"sync"
	"time"
	"unsafe"
)

const (
	// PageTableFirstSRVSlot réserve les 8 192 slots 950000..958191 du SRVHeap hôte (512 MiB)
	// pour les SRVs RAW 64 KiB de la Table de Pages GPU 2 niveaux (t0, space 2).
	// PageTableFirstUAVSlot réserve les 8 192 slots jumeaux 970000..978191 (+20000) pour les UAVs RAW
	// pointant sur le MÊME PagePoolBuf VRAM DEFAULT (persistance Compute UAV -> Mesh/Pixel SRV).
	PageTableFirstSRVSlot uint32 = 930000
	PageTableFirstUAVSlot uint32 = 950000
	PageTableUAVOffset    uint32 = PageTableFirstUAVSlot - PageTableFirstSRVSlot // 20000
	DefaultNullUAVSlot    uint32 = 990000
	BindlessUAVVASRVSlot  uint32 = 990001
	bindlessUAVVAMaxSlots uint32 = 1000000
	PageTableMaxViews     uint32 = 16384

	pageTablePageSize uint64 = 65536                  // 64 KiB par page (alignement matériel Xbox Series / D3D12)
	pageTableL1Bytes  uint64 = 4096 * 4               // 16 KiB (4096 régions de 256 MiB = 1 TiB / 40-bit VA)
	pageTableMaxBlks  uint32 = 512                    // Bloc 0 = nul, Blocs 1..511 = régions actives
	pageTableBlkBytes uint64 = 4096 * 8               // 32 KiB par bloc L2 (4096 pages 64 KiB * {view u32, startLo u32})
	pageTableBufBytes uint64 = pageTableL1Bytes + uint64(pageTableMaxBlks)*pageTableBlkBytes
	pagePoolBufBytes  uint64 = uint64(PageTableMaxViews) * pageTablePageSize // 512 MiB = 8 192 pages de 64 KiB en VRAM DEFAULT
	pageStageBufBytes uint64 = 32 << 20                                      // 32 MiB staging UPLOAD pour CopyBufferRegion -> PagePoolBuf
)

type pageBufEntry struct {
	pageKey       uint64 // guestVA >> 16
	guestVA       uint64 // aligné 64 KiB (pageKey << 16)
	poolOff       uint64
	srvSlot       uint32
	mapped        bool
	priority      bool
	failCount     uint8
	lastUsedFrame uint64
	lastHash      uint64
}

type ptRegItem struct {
	va       uint64
	size     uint64
	priority bool
}

var (
	procReadProcessMem = modK32Host.NewProc("ReadProcessMemory")
	ptRegMu            sync.Mutex
	ptPendingReg       []ptRegItem
	ptPendingPrio      []ptRegItem
)

// safeReadGuestPage copie de manière sûre jusqu'à len(dst) octets depuis guestVA via ReadProcessMemory
// sur le processus courant, évitant toute Access Violation (0xc0000005) si un thread du jeu libère la page.
func safeReadGuestPage(guestVA uint64, dst []byte) uint64 {
	var nRead uintptr
	r, _, _ := procReadProcessMem.Call(
		^uintptr(0), // GetCurrentProcess()
		uintptr(guestVA),
		uintptr(unsafe.Pointer(&dst[0])),
		uintptr(len(dst)),
		uintptr(unsafe.Pointer(&nRead)),
	)
	if r != 0 && nRead > 0 {
		return uint64(nRead)
	}
	if nRead > 0 {
		return uint64(nRead)
	}
	return 0
}

// RegisterHostGPUBuffer enregistre les pages 64 KiB d'un buffer GPU invité (allocation arrière-plan).
func RegisterHostGPUBuffer(guestVA, size uint64) {
	if guestVA < 0x10000 || guestVA >= 0x10000000000 || size == 0 {
		return
	}
	ptRegMu.Lock()
	if len(ptPendingReg) < 16384 {
		ptPendingReg = append(ptPendingReg, ptRegItem{va: guestVA, size: size})
	}
	ptRegMu.Unlock()
}

// RegisterHostGPUBufferPriority enregistre en priorité haute les buffers activement liés dans la trame
// (RootCBV, RootSRV, VB, IB) afin qu'ils ne soient jamais évincés ni bloqués par les allocations de démarrage.
func RegisterHostGPUBufferPriority(guestVA, size uint64) {
	if guestVA < 0x10000 || guestVA >= 0x10000000000 || size == 0 {
		return
	}
	ptRegMu.Lock()
	if len(ptPendingPrio) < 32768 {
		ptPendingPrio = append(ptPendingPrio, ptRegItem{va: guestVA, size: size, priority: true})
	}
	ptRegMu.Unlock()
}

// SyncHostPageTable synchronise la Table de Pages GPU 2 niveaux (t0, space 2) et le pool mémoire invité.
func SyncHostPageTable(isReadable func(uintptr, uint64) bool) {
	hostMu.Lock()
	h := hostInstance
	hostMu.Unlock()
	if h == nil || !h.Ready || isReadable == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.syncPageTableLocked(isReadable)
}

func (h *HostD3D12) initPageTable() {
	if h.Device == 0 || h.SRVHeap == 0 {
		return
	}
	h.PageTableBuf, h.PageTablePtr, h.PageTableGPU = h.createUploadBuffer(pageTableBufBytes)
	h.PageStageBuf, h.PageStagePtr, _ = h.createUploadBuffer(pageStageBufBytes)
	// PagePoolBuf en VRAM GPU pure (D3D12_HEAP_TYPE_DEFAULT + ALLOW_UNORDERED_ACCESS) :
	// permet aux Compute Shaders d'écrire (UAV) et aux Mesh/Pixel Shaders de lire (SRV) les mêmes pages 64 KiB !
	defHeap := d3d12HeapProperties{Type: 1 /* DEFAULT */, CreationNodeMask: 1, VisibleNodeMask: 1}
	poolDesc := d3d12ResourceDesc{
		Dimension:        1, // BUFFER
		Width:            pagePoolBufBytes,
		Height:           1,
		DepthOrArraySize: 1,
		MipLevels:        1,
		SampleCount:      1,
		Layout:           1,   // ROW_MAJOR
		Flags:            0x4, // D3D12_RESOURCE_FLAG_ALLOW_UNORDERED_ACCESS
	}
	var poolRes uintptr
	if int32(comCall(h.Device, 27,
		uintptr(unsafe.Pointer(&defHeap)), 0,
		uintptr(unsafe.Pointer(&poolDesc)),
		0xC0, // D3D12_RESOURCE_STATE_ALL_SHADER_RESOURCE (lisible dès le départ)
		0,
		uintptr(unsafe.Pointer(&guidID3D12Resource[0])),
		uintptr(unsafe.Pointer(&poolRes)),
	)) >= 0 && poolRes != 0 {
		h.PagePoolBuf = poolRes
		h.PagePoolGPU = uint64(comCall(poolRes, 11)) // GetGPUVirtualAddress
		h.PagePoolState = 0xC0
	}
	if h.PageTableBuf == 0 || h.PageTablePtr == 0 || h.PagePoolBuf == 0 || h.PageStageBuf == 0 || h.PageStagePtr == 0 {
		slog.Warn("Host D3D12 Table de Pages GPU 2 niveaux VRAM DEFAULT non initialisée")
		return
	}
	// Pré-remplit DefaultNullUAVSlot (979000) vers ComputeUAVBuf afin que toute écriture hors-page soit inoffensive
	if h.ComputeUAVBuf != 0 {
		nullUAV := d3d12BufferUAVDesc{
			Format:        39, // R32_TYPELESS
			ViewDimension: 1,  // BUFFER
			FirstElement:  0,
			NumElements:   (1 << 20) / 4,
			Flags:         1, // RAW
		}
		_ = comCall(h.Device, 19, h.ComputeUAVBuf, 0, uintptr(unsafe.Pointer(&nullUAV)), h.SRVCPUStart+uintptr(DefaultNullUAVSlot)*h.SRVStride)
	}
	// Table latérale BindlessUAVVABuf (1M slots * 8 octets = 8 MiB) au slot SRV 979001 :
	// associe chaque slot Bindless UAV1 (Buffer) à son adresse virtuelle 64-bit invitée dans PagePoolBuf VRAM DEFAULT,
	// permettant aux Compute Shaders d'écrire/atomiquer et aux Mesh/Pixel Shaders de lire les mêmes données sans conflit SRV/UAV.
	uavVABytes := uint64(bindlessUAVVAMaxSlots) * 8
	h.BindlessUAVVABuf, h.BindlessUAVVAPtr, h.BindlessUAVVAGPU = h.createUploadBuffer(uavVABytes)
	if h.BindlessUAVVABuf != 0 && h.BindlessUAVVAPtr != 0 {
		vaSlice := unsafe.Slice((*uint64)(*(*unsafe.Pointer)(unsafe.Pointer(&h.BindlessUAVVAPtr))), bindlessUAVVAMaxSlots)
		clear(vaSlice)
		vaSRV := d3d12BufferSRVDesc{
			Format:                  39,     // R32_TYPELESS
			ViewDimension:           1,      // BUFFER
			Shader4ComponentMapping: 0x1688, // DEFAULT
			FirstElement:            0,
			NumElements:             bindlessUAVVAMaxSlots * 2,
			Flags:                   1, // RAW
		}
		_ = comCall(h.Device, 18, h.BindlessUAVVABuf, uintptr(unsafe.Pointer(&vaSRV)), h.SRVCPUStart+uintptr(BindlessUAVVASRVSlot)*h.SRVStride)
	}
	// Initialise L1 à 0 (pointe vers Bloc 0) et pré-remplit Bloc 0 avec {DefaultNullSRVSlot, 0}
	// afin que toute lecture sur une adresse non mappée retourne 0 sans jamais provoquer de fault GPU.
	ptU32 := unsafe.Slice((*uint32)(*(*unsafe.Pointer)(unsafe.Pointer(&h.PageTablePtr))), pageTableBufBytes/4)
	clear(ptU32[:4096])
	blk0Start := pageTableL1Bytes / 4
	for i := uint64(0); i < 4096; i++ {
		ptU32[blk0Start+i*2] = DefaultNullSRVSlot
		ptU32[blk0Start+i*2+1] = 0
	}
	h.PageNextBlk = 1
	h.PageNextView = 0
	h.PagePoolOff = 0
	h.PageBufs = make(map[uint64]*pageBufEntry, 2048)
	slog.Info("Host D3D12 Table de Pages GPU 2 niveaux VRAM DEFAULT initialisée (paires SRV+UAV 64 KiB)",
		"ptMiB", pageTableBufBytes>>20,
		"poolMiB", pagePoolBufBytes>>20,
		"maxPages", PageTableMaxViews,
		"firstSRV", PageTableFirstSRVSlot,
		"firstUAV", PageTableFirstUAVSlot)
}

func (h *HostD3D12) mapSinglePageLocked(pageKey uint64, srvSlot uint32) {
	if h.PageTablePtr == 0 {
		return
	}
	ptU32 := unsafe.Slice((*uint32)(*(*unsafe.Pointer)(unsafe.Pointer(&h.PageTablePtr))), pageTableBufBytes/4)
	l1 := (pageKey >> 12) & 0xFFF
	l2 := pageKey & 0xFFF
	blk := ptU32[l1]
	if blk == 0 {
		if h.PageNextBlk >= pageTableMaxBlks {
			return
		}
		blk = h.PageNextBlk
		h.PageNextBlk++
		bOff := (pageTableL1Bytes + uint64(blk)*pageTableBlkBytes) / 4
		for i := uint64(0); i < 4096; i++ {
			ptU32[bOff+i*2] = DefaultNullSRVSlot
			ptU32[bOff+i*2+1] = 0
		}
		ptU32[l1] = blk
	}
	eOff := (pageTableL1Bytes + uint64(blk)*pageTableBlkBytes)/4 + l2*2
	ptU32[eOff] = srvSlot
	ptU32[eOff+1] = uint32(pageKey << 16) // Toujours aligné 64 KiB -> vaLo - startLo == vaLo & 0xFFFF >= 0 !
}

func (h *HostD3D12) syncPageTableLocked(isReadable func(uintptr, uint64) bool) {
	if h.PageTablePtr == 0 || h.PagePoolBuf == 0 || h.PageStageBuf == 0 || h.PageStagePtr == 0 || h.PageBufs == nil {
		return
	}
	h.PageFrame++
	// 1. Draine les plages enregistrées (prioritaires en premier !) et les découpe en pages alignées de 64 KiB
	ptRegMu.Lock()
	pendingPrio := ptPendingPrio
	ptPendingPrio = nil
	pendingBg := ptPendingReg
	ptPendingReg = nil
	ptRegMu.Unlock()

	pending := make([]ptRegItem, 0, len(pendingPrio)+len(pendingBg))
	pending = append(pending, pendingPrio...)
	pending = append(pending, pendingBg...)

	for _, r := range pending {
		sz := r.size
		if sz > (4 << 20) {
			sz = 4 << 20 // Cap à 4 MiB (64 pages) par enregistrement
		}
		startPage := r.va >> 16
		endPage := (r.va + sz - 1) >> 16
		for p := startPage; p <= endPage; p++ {
			if cur, ok := h.PageBufs[p]; ok {
				if r.priority {
					cur.priority = true
					cur.lastUsedFrame = h.PageFrame
					if !cur.mapped && cur.failCount > 0 {
						cur.failCount = 0
						h.PageUnmapped = append(h.PageUnmapped, cur)
					}
				}
				continue
			}
			// Réserve les 2 048 derniers slots exclusivement aux buffers prioritaires actifs de la scène 3D !
			limit := int(PageTableMaxViews)
			if !r.priority {
				limit = int(PageTableMaxViews) - 2048
			}
			if len(h.PageBufs) >= limit {
				if !r.priority {
					break
				}
				// Éviction LRU : d'abord une page non prioritaire, sinon la plus ancienne page d'une trame précédente
				// afin que les buffers RootSRV/Meshlet de la trame 3D courante soient TOUJOURS mappés !
				var victim *pageBufEntry
				for _, cand := range h.PageBufs {
					if !cand.priority {
						victim = cand
						break
					}
					if cand.lastUsedFrame < h.PageFrame && (victim == nil || cand.lastUsedFrame < victim.lastUsedFrame) {
						victim = cand
						if cand.lastUsedFrame+60 < h.PageFrame {
							break
						}
					}
				}
				if victim == nil {
					break
				}
				if victim.mapped {
					h.mapSinglePageLocked(victim.pageKey, DefaultNullSRVSlot)
				}
				delete(h.PageBufs, victim.pageKey)
				ne := &pageBufEntry{
					pageKey:       p,
					guestVA:       p << 16,
					poolOff:       victim.poolOff,
					srvSlot:       victim.srvSlot,
					priority:      true,
					lastUsedFrame: h.PageFrame,
				}
				h.PageBufs[p] = ne
				h.PageUnmapped = append(h.PageUnmapped, ne)
				continue
			}
			ne := &pageBufEntry{
				pageKey:       p,
				guestVA:       p << 16,
				priority:      r.priority,
				lastUsedFrame: h.PageFrame,
			}
			h.PageBufs[p] = ne
			h.PageUnmapped = append(h.PageUnmapped, ne)
		}
	}

	stageSlice := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.PageStagePtr))), pageStageBufBytes)
	type pageUploadOp struct {
		stageOff uint64
		poolOff  uint64
	}
	var uploads []pageUploadOp
	var stageOff uint64
	var pageTmp [pageTablePageSize]byte
	tStart := time.Now()
	var copiedBytes uint64
	var newMapped, refreshed uint32
	const maxBytesPerFrame uint64 = 8 << 20
	const maxPrioBytesPerFrame uint64 = 32 << 20

	// 2. Mappe EN PRIORITÉ toutes les nouvelles pages non mappées (h.PageUnmapped) avant de rafraîchir les anciennes,
	// afin que les buffers RootSRV/Meshlet de la scène 3D soient visibles dès la trame 1 !
	mapOneEntry := func(e *pageBufEntry) bool {
		if e.mapped {
			return true
		}
		if e.srvSlot == 0 && h.PageNextView >= PageTableMaxViews {
			return false
		}
		if stageOff+pageTablePageSize > pageStageBufBytes {
			return false
		}
		copyLen := safeReadGuestPage(e.guestVA, pageTmp[:])
		if copyLen == 0 {
			return false
		}
		off := e.poolOff
		srvSlot := e.srvSlot
		if srvSlot == 0 {
			off = uint64(h.PageNextView) * pageTablePageSize
			srvSlot = PageTableFirstSRVSlot + h.PageNextView
			h.PageNextView++
			h.PagePoolOff = uint64(h.PageNextView) * pageTablePageSize
		}
		dst := stageSlice[stageOff : stageOff+pageTablePageSize]
		if copyLen < pageTablePageSize {
			clear(dst[copyLen:])
		}
		copy(dst[:copyLen], pageTmp[:copyLen])
		uploads = append(uploads, pageUploadOp{stageOff: stageOff, poolOff: off})
		stageOff += pageTablePageSize

		e.poolOff = off
		e.srvSlot = srvSlot
		srv := d3d12BufferSRVDesc{
			Format:                  39,     // DXGI_FORMAT_R32_TYPELESS
			ViewDimension:           1,      // BUFFER
			Shader4ComponentMapping: 0x1688, // DEFAULT
			FirstElement:            off / 4,
			NumElements:             uint32(pageTablePageSize / 4),
			Flags:                   1, // RAW
		}
		cpuSRV := h.SRVCPUStart + uintptr(e.srvSlot)*h.SRVStride
		_ = comCall(h.Device, 18, h.PagePoolBuf, uintptr(unsafe.Pointer(&srv)), cpuSRV)
		// Vue UAV jumelle au slot srvSlot + PageTableUAVOffset (+20000) sur le MÊME PagePoolBuf VRAM DEFAULT !
		uav := d3d12BufferUAVDesc{
			Format:        39, // DXGI_FORMAT_R32_TYPELESS
			ViewDimension: 1,  // BUFFER
			FirstElement:  off / 4,
			NumElements:   uint32(pageTablePageSize / 4),
			Flags:         1, // RAW
		}
		cpuUAV := h.SRVCPUStart + uintptr(e.srvSlot+PageTableUAVOffset)*h.SRVStride
		_ = comCall(h.Device, 19, h.PagePoolBuf, 0, uintptr(unsafe.Pointer(&uav)), cpuUAV)

		h.mapSinglePageLocked(e.pageKey, e.srvSlot)
		e.mapped = true
		e.lastHash = fastBufSampleHash(dst)
		copiedBytes += copyLen
		newMapped++
		return true
	}

	if len(h.PageUnmapped) > 0 {
		// Mappe d'abord les pages prioritaires de la trame courante (ordre inverse = plus récentes en premier !),
		// puis les autres pages prioritaires, puis l'arrière-plan. Abandonne les pages illisibles après 2 échecs
		// pour ne jamais bloquer la file avec des VirtualQuery inutiles.
		rem := make([]*pageBufEntry, 0, len(h.PageUnmapped))
		for pass := 0; pass < 2; pass++ {
			wantPrio := pass == 0
			budgetBytes := maxBytesPerFrame
			budgetTime := 5 * time.Millisecond
			if wantPrio {
				budgetBytes = maxPrioBytesPerFrame
				budgetTime = 25 * time.Millisecond
			}
			for i := len(h.PageUnmapped) - 1; i >= 0; i-- {
				e := h.PageUnmapped[i]
				if e.priority != wantPrio {
					continue
				}
				if cur, ok := h.PageBufs[e.pageKey]; !ok || cur != e || e.mapped {
					continue
				}
				if copiedBytes >= budgetBytes || time.Since(tStart) > budgetTime {
					rem = append(rem, e)
					continue
				}
				if !mapOneEntry(e) {
					e.failCount++
					if e.failCount < 2 {
						rem = append(rem, e)
					}
				}
			}
		}
		h.PageUnmapped = rem
	}

	// 3. Rafraîchit EN PRIORITÉ les pages actives de la trame courante (constantes caméra, instances, CBV ring buffer)
	for pass := 0; pass < 2; pass++ {
		wantActive := pass == 0
		budgetBytes := maxBytesPerFrame
		budgetTime := 5 * time.Millisecond
		if wantActive {
			budgetBytes = maxPrioBytesPerFrame
			budgetTime = 15 * time.Millisecond
		}
		for _, e := range h.PageBufs {
			if copiedBytes >= budgetBytes || time.Since(tStart) > budgetTime {
				break
			}
			if !e.mapped {
				continue
			}
			isActive := e.priority && e.lastUsedFrame+2 >= h.PageFrame
			if isActive != wantActive {
				continue
			}
			nRead := safeReadGuestPage(e.guestVA, pageTmp[:])
			if nRead == 0 {
				continue
			}
			hv := fastBufSampleHash(pageTmp[:nRead])
			if hv != e.lastHash {
				if stageOff+pageTablePageSize > pageStageBufBytes {
					break
				}
				dst := stageSlice[stageOff : stageOff+pageTablePageSize]
				if nRead < pageTablePageSize {
					clear(dst[nRead:])
				}
				copy(dst[:nRead], pageTmp[:nRead])
				uploads = append(uploads, pageUploadOp{stageOff: stageOff, poolOff: e.poolOff})
				stageOff += pageTablePageSize
				e.lastHash = hv
				copiedBytes += nRead
				refreshed++
			}
		}
	}

	// 4. Transfère en un seul batch GPU (CopyBufferRegion) les pages modifiées du staging UPLOAD vers PagePoolBuf VRAM DEFAULT
	if len(uploads) > 0 && h.CmdAlloc != 0 && h.CmdList != 0 && h.Queue != 0 {
		_ = comCall(h.CmdAlloc, 8) // Reset
		_ = comCall(h.CmdList, 10, h.CmdAlloc, 0)
		oldState := h.PagePoolState
		if oldState != 0x400 {
			br1 := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: oldState, StateAfter: 0x400 /* COPY_DEST */}
			_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br1)))
		}
		for _, up := range uploads {
			// ID3D12GraphicsCommandList::CopyBufferRegion (slot 15)
			_ = comCall(h.CmdList, 15, h.PagePoolBuf, uintptr(up.poolOff), h.PageStageBuf, uintptr(up.stageOff), uintptr(pageTablePageSize))
		}
		br2 := d3d12ResourceBarrier{Resource: h.PagePoolBuf, Subresource: 0xFFFFFFFF, StateBefore: 0x400, StateAfter: 0xC0 /* ALL_SHADER_RESOURCE */}
		_ = comCall(h.CmdList, 26, 1, uintptr(unsafe.Pointer(&br2)))
		h.PagePoolState = 0xC0
		_ = comCall(h.CmdList, 9) // Close
		lists := [1]uintptr{h.CmdList}
		_ = comCall(h.Queue, 10, 1, uintptr(unsafe.Pointer(&lists[0])))
		h.waitGPU()
	}

	if (newMapped > 0 || refreshed > 0) && !h.pageTableLogged {
		h.pageTableLogged = true
		slog.Info("Host D3D12 Table de Pages GPU 2 niveaux active",
			"mappedPages", h.PageNextView,
			"l2Blocks", h.PageNextBlk-1,
			"poolMiB", h.PagePoolOff>>20,
			"newMapped", newMapped,
			"refreshed", refreshed)
	}
}

func fastBufSampleHash(b []byte) uint64 {
	var h uint64 = 14695981039346656037
	step := len(b) / 32
	if step < 4 {
		step = 4
	}
	for i := 0; i+4 <= len(b); i += step {
		v := uint64(b[i]) | (uint64(b[i+1]) << 8) | (uint64(b[i+2]) << 16) | (uint64(b[i+3]) << 24)
		h ^= v
		h *= 1099511628211
	}
	return h
}
