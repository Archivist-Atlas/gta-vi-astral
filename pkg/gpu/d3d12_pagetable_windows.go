//go:build windows

package gpu

import (
	"log/slog"
	"sync"
	"time"
	"unsafe"
)

const (
	// PageTableFirstSRVSlot réserve les 8 192 slots 950000..958191 du SRVHeap hôte (512 Mio)
	// pour les pages 64 KiB (ByteAddressBuffer RAW) de la Table de Pages GPU 2 niveaux (t0, space 2).
	PageTableFirstSRVSlot uint32 = 950000
	PageTableMaxViews     uint32 = 8192

	pageTablePageSize uint64 = 65536                  // 64 KiB par page (alignement matériel Xbox Series / D3D12)
	pageTableL1Bytes  uint64 = 4096 * 4               // 16 KiB (4096 régions de 256 MiB = 1 TiB / 40-bit VA)
	pageTableMaxBlks  uint32 = 512                    // Bloc 0 = nul, Blocs 1..511 = régions actives
	pageTableBlkBytes uint64 = 4096 * 8               // 32 KiB par bloc L2 (4096 pages 64 KiB * {view u32, startLo u32})
	pageTableBufBytes uint64 = pageTableL1Bytes + uint64(pageTableMaxBlks)*pageTableBlkBytes
	pagePoolBufBytes  uint64 = uint64(PageTableMaxViews) * pageTablePageSize // 256 MiB = 4 096 pages de 64 KiB (1:1)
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
	h.PagePoolBuf, h.PagePoolPtr, h.PagePoolGPU = h.createUploadBuffer(pagePoolBufBytes)
	if h.PageTableBuf == 0 || h.PageTablePtr == 0 || h.PagePoolBuf == 0 || h.PagePoolPtr == 0 {
		slog.Warn("Host D3D12 Table de Pages GPU 2 niveaux non initialisée")
		return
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
	slog.Info("Host D3D12 Table de Pages GPU 2 niveaux initialisée (t0, space 2, pages 64 KiB)",
		"ptMiB", pageTableBufBytes>>20,
		"poolMiB", pagePoolBufBytes>>20,
		"maxPages", PageTableMaxViews,
		"firstSlot", PageTableFirstSRVSlot)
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
	if h.PageTablePtr == 0 || h.PagePoolPtr == 0 || h.PageBufs == nil {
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

	poolSlice := unsafe.Slice((*byte)(*(*unsafe.Pointer)(unsafe.Pointer(&h.PagePoolPtr))), pagePoolBufBytes)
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
		dst := poolSlice[off : off+pageTablePageSize]
		if copyLen < pageTablePageSize {
			clear(dst[copyLen:])
		}
		copy(dst[:copyLen], pageTmp[:copyLen])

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
		cpuH := h.SRVCPUStart + uintptr(e.srvSlot)*h.SRVStride
		_ = comCall(h.Device, 18, h.PagePoolBuf, uintptr(unsafe.Pointer(&srv)), cpuH)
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
				dst := poolSlice[e.poolOff : e.poolOff+pageTablePageSize]
				if nRead < pageTablePageSize {
					clear(dst[nRead:])
				}
				copy(dst[:nRead], pageTmp[:nRead])
				e.lastHash = hv
				copiedBytes += nRead
				refreshed++
			}
		}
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
