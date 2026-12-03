//go:build windows

package hle

import (
	"syscall"
	"testing"
	"unsafe"
)

func xgVtableCall(obj uintptr, slot int, args ...uintptr) uintptr {
	vtbl := *(*uintptr)(osPtr(obj))
	fn := *(*uintptr)(osPtr(vtbl + uintptr(slot)*8))
	callArgs := make([]uintptr, 0, len(args)+1)
	callArgs = append(callArgs, obj)
	callArgs = append(callArgs, args...)
	r, _, _ := syscall.SyscallN(fn, callArgs...)
	return r
}

func TestXGCOMLayoutTilingAndCopies(t *testing.T) {
	lt := &LiveTable{funcs: make(map[string]uintptr)}
	bindXG(lt)

	fnSuggest, _ := lt.Lookup("xg_xs.dll", "XGSuggestSwizzleMode")
	fnCreate, _ := lt.Lookup("xg_xs.dll", "XGCreateTextureComputer")
	if fnSuggest == 0 || fnCreate == 0 {
		t.Fatal("exports xg_xs.dll introuvables")
	}

	// Utilise des tampons natifs non déplaçables (comme le binaire invité C/C++) car
	// SyscallN -> NewCallback sur la même goroutine peut déplacer la pile Go.
	allocNative := func(n uintptr) uintptr {
		p, _, _ := k32VirtualAlloc.Call(0, n, 0x3000, 0x04)
		if p == 0 {
			t.Fatalf("VirtualAlloc(%d) échoué", n)
		}
		t.Cleanup(func() { _, _, _ = k32VirtualFree.Call(p, 0, memReleaseFlag) })
		return p
	}

	// 1. XGSuggestSwizzleMode
	descPtr := allocNative(64)
	outSwzPtr := allocNative(16)
	desc := (*xgResourceDesc)(osPtr(descPtr))
	*desc = xgResourceDesc{
		Dimension:    3, // Texture2D
		Width:        256,
		Height:       256,
		DepthOrArray: 1,
		Mips:         1,
		Format:       98, // BC7_UNORM
		Samples:      1,
	}
	if hr, _, _ := syscall.SyscallN(fnSuggest, descPtr, 0, outSwzPtr); hr != hresultOK || *(*uint32)(osPtr(outSwzPtr)) != 0x105 {
		t.Fatalf("Suggest default: hr=0x%x swz=0x%x want 0x105", hr, *(*uint32)(osPtr(outSwzPtr)))
	}
	desc.Flags = 1 // ALLOW_RENDER_TARGET
	_, _, _ = syscall.SyscallN(fnSuggest, descPtr, 0, outSwzPtr)
	if *(*uint32)(osPtr(outSwzPtr)) != 0x11B {
		t.Fatalf("Suggest RT: got 0x%x want 0x11B", *(*uint32)(osPtr(outSwzPtr)))
	}
	desc.Flags = 2 // ALLOW_DEPTH_STENCIL
	_, _, _ = syscall.SyscallN(fnSuggest, descPtr, 0, outSwzPtr)
	if *(*uint32)(osPtr(outSwzPtr)) != 0x118 {
		t.Fatalf("Suggest DS: got 0x%x want 0x118", *(*uint32)(osPtr(outSwzPtr)))
	}
	desc.Dimension = 2 // Texture1D
	_, _, _ = syscall.SyscallN(fnSuggest, descPtr, 0, outSwzPtr)
	if *(*uint32)(osPtr(outSwzPtr)) != 0x100 {
		t.Fatalf("Suggest 1D: got 0x%x want 0x100", *(*uint32)(osPtr(outSwzPtr)))
	}

	// 2. 256x256 BC7 chaîne complète (9 mips), SW_64KB_D (0x10A)
	*desc = xgResourceDesc{
		Dimension:    3,
		Width:        256,
		Height:       256,
		DepthOrArray: 1,
		Mips:         0,
		Format:       98,
		Samples:      1,
		Layout:       0x10A,
	}
	compOutPtr := allocNative(16)
	if hr, _, _ := syscall.SyscallN(fnCreate, descPtr, compOutPtr); hr != hresultOK || *(*uintptr)(osPtr(compOutPtr)) == 0 {
		t.Fatalf("XGCreateTextureComputer échoué: hr=0x%x comp=0x%x", hr, *(*uintptr)(osPtr(compOutPtr)))
	}
	comp := *(*uintptr)(osPtr(compOutPtr))

	base := allocNative(0x1B40)
	if hr := xgVtableCall(comp, 2, base); hr != hresultOK {
		t.Fatalf("GetResourceLayout échoué: hr=0x%x", hr)
	}
	totalSize := *(*uint64)(osPtr(base + 0x00))
	totalAlign := *(*uint64)(osPtr(base + 0x08))
	numMips := *(*uint32)(osPtr(base + 0x10))
	numPlanes := *(*uint32)(osPtr(base + 0x14))
	if totalSize != 131072 || totalAlign != 65536 || numMips != 9 || numPlanes != 1 {
		t.Fatalf("LayoutOut header invalide: size=%d align=%d mips=%d planes=%d", totalSize, totalAlign, numMips, numPlanes)
	}

	p0 := base + 0x18
	stdMips := *(*uint32)(osPtr(p0 + 0x2C))
	tailMips := *(*uint32)(osPtr(p0 + 0x30))
	elemBytes := *(*uint32)(osPtr(p0 + 0x28))
	if stdMips != 1 || tailMips != 8 || elemBytes != 16 {
		t.Fatalf("PlaneOut invalide: std=%d tail=%d bpe=%d", stdMips, tailMips, elemBytes)
	}

	m0 := p0 + 0x38
	m0Off := *(*uint64)(osPtr(m0 + 0x08))
	m0Pitch := *(*uint32)(osPtr(m0 + 0x1C))
	if m0Off != 65536 || m0Pitch != 1024 {
		t.Fatalf("Mip0 invalide: off=%d pitch=%d want 65536/1024", m0Off, m0Pitch)
	}
	m1 := p0 + 0x38 + 0x70
	m1Off := *(*uint64)(osPtr(m1 + 0x08))
	m1InTail := *(*uint32)(osPtr(m1 + 0x64))
	if m1Off != 32768 || m1InTail != 1 {
		t.Fatalf("Mip1 tail invalide: off=%d inTail=%d want 32768/1", m1Off, m1InTail)
	}

	// 3. CopyIntoSubresource / CopyFromSubresource sur tous les 9 mips
	tiledPtr := allocNative(uintptr(totalSize))
	srcBufPtr := allocNative(uintptr(totalSize))
	backBufPtr := allocNative(uintptr(totalSize))
	for mip := uint32(0); mip < 9; mip++ {
		mp := p0 + 0x38 + uintptr(mip)*0x70
		ew := *(*uint32)(osPtr(mp + 0x30))
		eh := *(*uint32)(osPtr(mp + 0x34))
		row := ew * 16
		nBytes := row * eh
		src := unsafe.Slice((*byte)(osPtr(srcBufPtr)), nBytes)
		for i := range src {
			src[i] = byte(i ^ int(mip))
		}
		if hr := xgVtableCall(comp, 8, tiledPtr, 0, uintptr(mip), srcBufPtr, uintptr(row), 0); hr != hresultOK {
			t.Fatalf("CopyInto mip %d: hr=0x%x", mip, hr)
		}
		back := unsafe.Slice((*byte)(osPtr(backBufPtr)), nBytes)
		clear(back)
		if hr := xgVtableCall(comp, 9, backBufPtr, 0, uintptr(mip), 0, tiledPtr, uintptr(row), 0); hr != hresultOK {
			t.Fatalf("CopyFrom mip %d: hr=0x%x", mip, hr)
		}
		for i := range src {
			if back[i] != src[i] {
				t.Fatalf("mip %d octet %d diffère: got 0x%02x want 0x%02x", mip, i, back[i], src[i])
			}
		}
	}

	// 4. GetResourceTiling : tuile 0 = tail, tuile 1 = mip 0
	tilesPtr := allocNative(16)
	packedPtr := allocNative(16)
	shapePtr := allocNative(16)
	countPtr := allocNative(16)
	subsPtr := allocNative(64)
	*(*uint32)(osPtr(countPtr)) = 4
	if hr := xgVtableCall(comp, 10, tilesPtr, packedPtr, shapePtr, countPtr, 0, subsPtr); hr != hresultOK {
		t.Fatalf("GetResourceTiling échoué: hr=0x%x", hr)
	}
	tiles := *(*uint32)(osPtr(tilesPtr))
	pStd := *(*uint8)(osPtr(packedPtr + 0))
	pTail := *(*uint8)(osPtr(packedPtr + 1))
	pTiles := *(*uint32)(osPtr(packedPtr + 4))
	pStart := *(*uint32)(osPtr(packedPtr + 8))
	count := *(*uint32)(osPtr(countPtr))
	s0Start := *(*uint32)(osPtr(subsPtr + 8))
	if tiles != 2 || pStd != 1 || pTail != 8 || pTiles != 1 || pStart != 0 || count != 1 || s0Start != 1 {
		t.Fatalf("GetResourceTiling mismatch: tiles=%d std=%d tail=%d tailTiles=%d tailStart=%d count=%d sub0Start=%d",
			tiles, pStd, pTail, pTiles, pStart, count, s0Start)
	}
	shape0 := *(*uint32)(osPtr(shapePtr + 0))
	shape1 := *(*uint32)(osPtr(shapePtr + 4))
	shape2 := *(*uint32)(osPtr(shapePtr + 8))
	if shape0 != 256 || shape1 != 256 || shape2 != 1 {
		t.Fatalf("tile shape mismatch: [%d %d %d] want [256 256 1]", shape0, shape1, shape2)
	}
	if ref := xgVtableCall(comp, 1); ref != 0 {
		t.Fatalf("Release final: got %d want 0", ref)
	}

	// 5. Mode 4 KiB doit retourner E_FAIL sur GetResourceTiling
	desc.Layout = 0x105
	*(*uintptr)(osPtr(compOutPtr)) = 0
	if hr, _, _ := syscall.SyscallN(fnCreate, descPtr, compOutPtr); hr != hresultOK {
		t.Fatalf("create 4K échoué: hr=0x%x", hr)
	}
	comp4K := *(*uintptr)(osPtr(compOutPtr))
	if hr := xgVtableCall(comp4K, 10, tilesPtr, 0, 0, 0, 0, 0); hr != hresultFail {
		t.Fatalf("GetResourceTiling 4K: got hr=0x%x want E_FAIL (0x%x)", hr, hresultFail)
	}
	xgVtableCall(comp4K, 1)

	// 6. GetTexelElementOffsetBytes linéaire (128x4 R16G16B16A16)
	*desc = xgResourceDesc{
		Dimension:    3,
		Width:        128,
		Height:       4,
		DepthOrArray: 1,
		Mips:         1,
		Format:       11, // R16G16B16A16_UNORM (8 B)
		Samples:      1,
		Layout:       0x100, // LINEAR
	}
	*(*uintptr)(osPtr(compOutPtr)) = 0
	if hr, _, _ := syscall.SyscallN(fnCreate, descPtr, compOutPtr); hr != hresultOK {
		t.Fatalf("create linear échoué: hr=0x%x", hr)
	}
	compLin := *(*uintptr)(osPtr(compOutPtr))
	bitPosPtr := allocNative(16)
	*(*uint32)(osPtr(bitPosPtr)) = 7
	off := xgVtableCall(compLin, 6, 0, 0, 3, 1, 0, 0, bitPosPtr)
	if off != (128+3)*8 || *(*uint32)(osPtr(bitPosPtr)) != 0 {
		t.Fatalf("GetTexelElementOffsetBytes: off=%d bit=%d want %d/0", off, *(*uint32)(osPtr(bitPosPtr)), (128+3)*8)
	}
	if oob := xgVtableCall(compLin, 6, 0, 0, 128, 0, 0, 0, 0); oob != 0 {
		t.Fatalf("GetTexelElementOffsetBytes OOB: got %d want 0", oob)
	}
	xgVtableCall(compLin, 1)
}
