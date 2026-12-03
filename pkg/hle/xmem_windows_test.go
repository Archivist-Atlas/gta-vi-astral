//go:build windows

package hle

import (
	"testing"
	"time"
)

func TestXMemPageToBaseO1LookupPerformance(t *testing.T) {
	p := newPhysAllocator()
	const nViews = 60000
	base := uintptr(0x600000000)
	for i := uintptr(0); i < nViews; i++ {
		p.registerViewLocked(physView{
			base:  base + i*xmemPageSize,
			size:  xmemPageSize,
			slice: physSlice{section: 1, index: i},
		})
	}
	// Ajoute une grande vue de 16 Mo (256 pages)
	bigBase := uintptr(0x700000000)
	p.registerViewLocked(physView{
		base:  bigBase,
		size:  256 * xmemPageSize,
		slice: physSlice{section: 2, index: 100},
	})

	t0 := time.Now()
	for i := uintptr(0); i < 5000; i++ {
		idx := (i * 11) % nViews
		s, ok := p.findSliceLocked(base + idx*xmemPageSize)
		if !ok || s.section != 1 || s.index != idx {
			t.Fatalf("findSliceLocked échoué pour page %d : got (%+v, %v)", idx, s, ok)
		}
	}
	sBig, ok := p.findSliceLocked(bigBase + 137*xmemPageSize)
	if !ok || sBig.section != 2 || sBig.index != 237 {
		t.Fatalf("findSliceLocked grande vue échoué : got (%+v, %v)", sBig, ok)
	}
	dt := time.Since(t0)
	if dt > 100*time.Millisecond {
		t.Fatalf("findSliceLocked trop lent (%v pour 5000 lookups sur %d vues)", dt, nViews)
	}
	t.Logf("O(1) XMem pageToBase OK : 5000 lookups sur %d vues en %v", nViews, dt)

	p.unregisterViewLocked(bigBase)
	if _, ok := p.findSliceLocked(bigBase + 137*xmemPageSize); ok {
		t.Fatalf("page encore trouvée après unregisterViewLocked")
	}
}
