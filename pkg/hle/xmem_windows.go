//go:build windows

package hle

import (
	"log/slog"
	"sync"
	"syscall"
	"unsafe"
)

const (
	xmemPageSize   uintptr = 64 << 10 // 64 KiB par page physique console
	xmemPageFrames uintptr = 16       // PFN en unités de 4 KiB (64 KiB / 4 KiB = 16)

	secReserve            uintptr = 0x04000000
	memCommitFlag         uintptr = 0x00001000
	memReleaseFlag        uintptr = 0x00008000
	memPreservePlacehold  uintptr = 0x00000002
	memReplacePlacehold   uintptr = 0x00004000
	pageRW                uintptr = 0x04
	invalidHandleVal      uintptr = ^uintptr(0)
)

var (
	k32CreateFileMappingW = k32.NewProc("CreateFileMappingW")
	k32MapViewOfFile      = k32.NewProc("MapViewOfFile")
	k32UnmapViewOfFile    = k32.NewProc("UnmapViewOfFile")
	k32CloseHandle        = k32.NewProc("CloseHandle")
	kbaseMapViewOfFile3   = kbase.NewProc("MapViewOfFile3")
	kbaseUnmapViewOfFile2 = kbase.NewProc("UnmapViewOfFile2")
)

type physSlice struct {
	section uintptr
	index   uintptr
}

type physView struct {
	base  uintptr
	size  uintptr
	slice physSlice
}

type physAllocator struct {
	mu                sync.Mutex
	nextPage          uintptr
	pages             map[uintptr]physSlice
	views             map[uintptr]physView
	pageToBase        map[uintptr]uintptr // index O(1) : (addr >> 16) -> vBase dans views
	unknownWriteWarns int
}

func newPhysAllocator() *physAllocator {
	return &physAllocator{
		nextPage:   0x100000, // 0 reste inutilisé, aligné sur 16 (PFN 4 KiB)
		pages:      make(map[uintptr]physSlice),
		views:      make(map[uintptr]physView),
		pageToBase: make(map[uintptr]uintptr),
	}
}

func (p *physAllocator) registerViewLocked(v physView) {
	p.views[v.base] = v
	for a := v.base; a < v.base+v.size; a += xmemPageSize {
		p.pageToBase[a>>16] = v.base
	}
}

func (p *physAllocator) unregisterViewLocked(vBase uintptr) (physView, bool) {
	v, ok := p.views[vBase]
	if !ok {
		return physView{}, false
	}
	delete(p.views, vBase)
	for a := v.base; a < v.base+v.size; a += xmemPageSize {
		if p.pageToBase[a>>16] == vBase {
			delete(p.pageToBase, a>>16)
		}
	}
	return v, true
}

func (p *physAllocator) allocate(flags, countPtr, pagesPtr uintptr) uintptr {
	if countPtr == 0 || pagesPtr == 0 {
		return 0
	}
	n := *(*uintptr)(osPtr(countPtr))
	if n == 0 {
		return 0
	}
	totalBytes := uint64(n) * uint64(xmemPageSize)
	hSection, _, callErr := k32CreateFileMappingW.Call(
		invalidHandleVal,
		0,
		pageRW|secReserve,
		uintptr(totalBytes>>32),
		uintptr(totalBytes&0xFFFFFFFF),
		0,
	)
	if hSection == 0 {
		slog.Error("XMemAllocatePhysicalPages: CreateFileMappingW échoué", "pages", n, "bytes", totalBytes, "err", callErr)
		return 0
	}

	p.mu.Lock()
	first := p.nextPage
	p.nextPage += n * xmemPageFrames
	out := unsafe.Slice((*uintptr)(osPtr(pagesPtr)), n)
	for i := uintptr(0); i < n; i++ {
		id := first + i*xmemPageFrames
		p.pages[id] = physSlice{section: hSection, index: i}
		out[i] = id
	}
	p.mu.Unlock()

	slog.Info("XMemAllocatePhysicalPages", "pages", n, "MiB", totalBytes/(1024*1024))
	return 1 // TRUE
}

func (p *physAllocator) free(n, pagesPtr uintptr) uintptr {
	if pagesPtr == 0 || n == 0 {
		return 1
	}
	in := unsafe.Slice((*uintptr)(osPtr(pagesPtr)), n)
	p.mu.Lock()
	for _, id := range in {
		delete(p.pages, id)
	}
	p.mu.Unlock()
	return 1
}

func (p *physAllocator) unmapLocked(base, length uintptr) {
	if length == 0 || kbaseUnmapViewOfFile2.Find() != nil {
		return
	}
	hProc, _, _ := k32GetCurrProc.Call()
	end := base + length
	var hits []physView
	if length == xmemPageSize {
		// Chemin rapide O(1) (99 % des appels Scatter / CopyPageMappingsBatchX)
		if vBase, ok := p.pageToBase[base>>16]; ok {
			if v, okV := p.views[vBase]; okV {
				hits = []physView{v}
			}
		}
	} else {
		seen := make(map[uintptr]struct{}, 4)
		for a := base; a < end; a += xmemPageSize {
			if vBase, ok := p.pageToBase[a>>16]; ok {
				if _, dup := seen[vBase]; !dup {
					seen[vBase] = struct{}{}
					if v, okV := p.views[vBase]; okV {
						hits = append(hits, v)
					}
				}
			}
		}
	}
	for _, h := range hits {
		p.unregisterViewLocked(h.base)
		_, _, _ = kbaseUnmapViewOfFile2.Call(hProc, h.base, memPreservePlacehold)
		// Préserve les tranches gauche et droite de la vue qui débordent de [base, end) :
		// sinon démappage d'une page 64 KiB au milieu d'un bloc 64 Mo rend toute la zone non inscriptible !
		if h.base < base {
			p.mapRunLocked(h.base, base-h.base, h.slice)
		}
		if h.base+h.size > end {
			rightSlice := physSlice{
				section: h.slice.section,
				index:   h.slice.index + (end-h.base)/xmemPageSize,
			}
			p.mapRunLocked(end, (h.base+h.size)-end, rightSlice)
		}
	}
}

func (p *physAllocator) mapRunLocked(base, length uintptr, first physSlice) bool {
	if kbaseMapViewOfFile3.Find() != nil {
		return false
	}
	hProc, _, _ := k32GetCurrProc.Call()
	// Scinde le placeholder autour de [base, base+length) (échoue sans gravité si déjà exact)
	_, _, _ = k32VirtualFree.Call(base, length, memReleaseFlag|memPreservePlacehold)

	offset := uint64(first.index) * uint64(xmemPageSize)
	view, _, callErr := kbaseMapViewOfFile3.Call(
		first.section,
		hProc,
		base,
		uintptr(offset),
		length,
		memReplacePlacehold,
		pageRW,
		0,
		0,
	)
	if view != base {
		slog.Warn("XMemMapPhysicalPages: MapViewOfFile3 échoué", "base", base, "len", length, "err", callErr)
		return false
	}
	committed, _, commitErr := k32VirtualAlloc.Call(base, length, memCommitFlag, pageRW)
	if committed == 0 {
		slog.Warn("XMemMapPhysicalPages: VirtualAlloc(COMMIT) échoué", "base", base, "len", length, "err", commitErr)
		_, _, _ = kbaseUnmapViewOfFile2.Call(hProc, view, memPreservePlacehold)
		return false
	}
	p.registerViewLocked(physView{base: base, size: length, slice: first})
	return true
}

func (p *physAllocator) mapPages(address, n, pagesPtr uintptr) uintptr {
	if address == 0 || n == 0 {
		return address
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if pagesPtr != 0 && n == 1 {
		id0 := *(*uintptr)(osPtr(pagesPtr))
		if want, okW := p.pages[id0]; okW {
			if cur, okC := p.findSliceLocked(address); okC && cur == want {
				return address
			}
		}
	}
	p.unmapLocked(address, n*xmemPageSize)
	if pagesPtr == 0 {
		return address
	}
	ids := unsafe.Slice((*uintptr)(osPtr(pagesPtr)), n)
	for i := uintptr(0); i < n; {
		first, ok := p.pages[ids[i]]
		if !ok {
			slog.Warn("XMemMapPhysicalPages: page inconnue (allocation secours 64 KiB)", "addr", address, "n", n, "idx", i, "page", ids[i], "maxPage", p.nextPage)
			hSec, _, _ := k32CreateFileMappingW.Call(invalidHandleVal, 0, pageRW|secReserve, 0, xmemPageSize, 0)
			if hSec == 0 {
				return 0
			}
			first = physSlice{section: hSec, index: 0}
			p.pages[ids[i]] = first
		}
		run := uintptr(1)
		for i+run < n {
			next, okN := p.pages[ids[i+run]]
			if !okN || next.section != first.section || next.index != first.index+run {
				break
			}
			run++
		}
		if !p.mapRunLocked(address+i*xmemPageSize, run*xmemPageSize, first) {
			return 0
		}
		i += run
	}
	return address
}

func (p *physAllocator) mapScatter(addressesPtr, n, pagesPtr uintptr) uintptr {
	if addressesPtr == 0 {
		return 0
	}
	addrs := unsafe.Slice((*uintptr)(osPtr(addressesPtr)), n)
	var ids []uintptr
	if pagesPtr != 0 {
		ids = unsafe.Slice((*uintptr)(osPtr(pagesPtr)), n)
	}
	for i := uintptr(0); i < n; i++ {
		var pArg uintptr
		if ids != nil && ids[i] != 0 {
			pArg = pagesPtr + i*unsafe.Sizeof(uintptr(0))
		}
		if p.mapPages(addrs[i], 1, pArg) == 0 {
			return 0
		}
	}
	return 1
}

var globalPhysAlloc *physAllocator

// xmemMapAlias aliase les pages physiques déjà mappées à [from, from+length) vers [to, to+length)
// (utilisé par ID3D12CommandQueueX::CopyPageMappingsBatchX pour le streaming de textures GTA VI).
// Si from == 0, la plage [to, to+length) est simplement démappée en préservant le placeholder.
func xmemMapAlias(to, from, length uint64) bool {
	if globalPhysAlloc == nil || to == 0 || length == 0 {
		return true
	}
	return globalPhysAlloc.mapAlias(uintptr(to), uintptr(from), uintptr(length))
}

func (p *physAllocator) findSliceLocked(addr uintptr) (physSlice, bool) {
	vBase, ok := p.pageToBase[addr>>16]
	if !ok {
		return physSlice{}, false
	}
	v, ok := p.views[vBase]
	if !ok || addr < vBase || addr >= vBase+v.size {
		return physSlice{}, false
	}
	pageOff := (addr - vBase) / xmemPageSize
	return physSlice{section: v.slice.section, index: v.slice.index + pageOff}, true
}

func (p *physAllocator) mapAlias(to, from, length uintptr) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.unmapLocked(to, length)
	if from == 0 {
		return true
	}
	nPages := length / xmemPageSize
	for i := uintptr(0); i < nPages; {
		first, ok := p.findSliceLocked(from + i*xmemPageSize)
		if !ok {
			return false
		}
		run := uintptr(1)
		for i+run < nPages {
			next, okN := p.findSliceLocked(from + (i+run)*xmemPageSize)
			if !okN || next.section != first.section || next.index != first.index+run {
				break
			}
			run++
		}
		if !p.mapRunLocked(to+i*xmemPageSize, run*xmemPageSize, first) {
			return false
		}
		i += run
	}
	return true
}

// xmemWritePhysical écrit data dans une liste de pages physiques 64 KiB XMem
// en commençant à offset (0..65535) dans la première page (utilisé par DirectStorage PAGE_DESTINATION).
func xmemWritePhysical(pages []uintptr, offset int, data []byte) bool {
	if globalPhysAlloc == nil || len(pages) == 0 || len(data) == 0 {
		return false
	}
	return globalPhysAlloc.writePhysical(pages, offset, data)
}

func (p *physAllocator) writePhysical(pages []uintptr, offset int, data []byte) bool {
	p.mu.Lock()
	slices := make([]physSlice, len(pages))
	valid := make([]bool, len(pages))
	for i, id := range pages {
		if id == 0 {
			continue
		}
		s, ok := p.pages[id]
		if !ok {
			if p.unknownWriteWarns < 8 {
				p.unknownWriteWarns++
				slog.Warn("XMem writePhysical: page physique inconnue ignorée", "idx", i, "page", id, "totalPages", len(pages))
			}
			continue
		}
		slices[i] = s
		valid[i] = true
	}
	p.mu.Unlock()

	const fileMapWrite = 0x0002
	remaining := data
	curOff := offset
	for i := 0; i < len(slices) && len(remaining) > 0; {
		if !valid[i] {
			skip := int(xmemPageSize) - curOff
			if skip > len(remaining) {
				skip = len(remaining)
			}
			remaining = remaining[skip:]
			curOff = 0
			i++
			continue
		}
		first := slices[i]
		run := 1
		for i+run < len(slices) && valid[i+run] {
			next := slices[i+run]
			if next.section != first.section || next.index != first.index+uintptr(run) {
				break
			}
			run++
		}
		runBytes := uintptr(run) * xmemPageSize
		fileOff := uint64(first.index) * uint64(xmemPageSize)
		view, _, _ := k32MapViewOfFile.Call(
			first.section,
			fileMapWrite,
			uintptr(fileOff>>32),
			uintptr(fileOff&0xFFFFFFFF),
			runBytes,
		)
		if view == 0 {
			return false
		}
		// Commit des pages réservées (SEC_RESERVE) avant écriture
		_, _, _ = k32VirtualAlloc.Call(view, runBytes, memCommitFlag, pageRW)
		avail := int(runBytes) - curOff
		if avail > len(remaining) {
			avail = len(remaining)
		}
		if avail > 0 {
			dst := unsafe.Slice((*byte)(osPtr(view+uintptr(curOff))), avail)
			copy(dst, remaining[:avail])
			remaining = remaining[avail:]
		}
		_, _, _ = k32UnmapViewOfFile.Call(view)
		curOff = 0
		i += run
	}
	return len(remaining) == 0
}

// bindXMemPhysical enregistre les fonctions de pages physiques XMem dans LiveTable.
func bindXMemPhysical(t *LiveTable) {
	phys := newPhysAllocator()
	globalPhysAlloc = phys
	t.bind("xmem.dll", "XMemAllocatePhysicalPages", syscall.NewCallback(phys.allocate))
	t.bind("xmem.dll", "XMemFreePhysicalPages", syscall.NewCallback(phys.free))
	t.bind("xmem.dll", "XMemMapPhysicalPages", syscall.NewCallback(phys.mapPages))
	t.bind("xmem.dll", "XMemMapPhysicalPagesScatter", syscall.NewCallback(phys.mapScatter))
	t.bind("xmem.dll", "XMemTransferMemory", syscall.NewCallback(func(kind, size uintptr) uintptr { return 1 }))
}
