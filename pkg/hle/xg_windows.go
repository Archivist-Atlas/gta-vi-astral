//go:build windows

package hle

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"github.com/Archivist-Atlas/gta-vi-astral/pkg/formats"
)

const (
	hresultFail uintptr = 0x80004005
	hresultOOM  uintptr = 0x8007000E
)

func xgFormatMetrics(dxgiFmt uint32) (bpe uint32, block uint32) {
	if f, ok := formats.LookupDXGIFormat(dxgiFmt); ok {
		return f.Bytes, f.Block
	}
	switch dxgiFmt {
	case 5, 6, 7, 8: // R32G32B32
		return 12, 1
	default:
		return 4, 1
	}
}

// xgResourceDesc correspond à D3D12_RESOURCE_DESC (0x38 octets).
type xgResourceDesc struct {
	Dimension    uint32
	_pad0        uint32
	Alignment    uint64
	Width        uint64
	Height       uint32
	DepthOrArray uint16
	Mips         uint16
	Format       uint32
	Samples      uint32
	Quality      uint32
	Layout       uint32
	Flags        uint32
}

type xgComputerState struct {
	refs atomic.Int32
	desc xgResourceDesc
	mips uint32
	tex  *formats.RDNA2Texture
}

func xgSuggestSwizzle(desc xgResourceDesc) formats.Swizzle {
	const (
		tex1D   = 2
		allowRT = 1
		allowDS = 2
	)
	if desc.Dimension == tex1D {
		return formats.SwizzleLinear
	}
	if desc.Flags&allowDS != 0 {
		return formats.Swizzle64KB_Z_X
	}
	if desc.Flags&allowRT != 0 {
		return formats.Swizzle64KB_R_X
	}
	return formats.Swizzle4KB_S
}

func xgBuildComputerState(desc xgResourceDesc) (*xgComputerState, bool) {
	var dim formats.TextureDim
	switch desc.Dimension {
	case 2:
		dim = formats.Tex1D
	case 3:
		dim = formats.Tex2D
	case 4:
		dim = formats.Tex3D
	default:
		return nil, false
	}

	var swz formats.Swizzle
	switch {
	case desc.Layout == 0:
		swz = xgSuggestSwizzle(desc)
	case desc.Layout == 1:
		swz = formats.SwizzleLinear
	case desc.Layout&^uint32(0xFF) == 0x100:
		swz = formats.Swizzle(desc.Layout & 0xFF)
	default:
		return nil, false
	}

	if desc.Width > 0xFFFFFFFF {
		return nil, false
	}
	depthOrArr := uint32(desc.DepthOrArray)
	if depthOrArr == 0 {
		depthOrArr = 1
	}
	samples := desc.Samples
	if samples == 0 {
		samples = 1
	}
	tex, err := formats.NewRDNA2Texture(formats.RDNA2TextureDesc{
		Dimension:    dim,
		Width:        uint32(desc.Width),
		Height:       desc.Height,
		DepthOrArray: depthOrArr,
		Mips:         uint32(desc.Mips),
		Format:       desc.Format,
		Samples:      samples,
		Swizzle:      swz,
	})
	if err != nil {
		return nil, false
	}
	mips := uint32(len(tex.Planes[0].Layout.Mips))
	if mips == 0 || mips > 15 {
		return nil, false
	}
	st := &xgComputerState{
		desc: desc,
		mips: mips,
		tex:  tex,
	}
	st.refs.Store(1)
	return st, true
}

func xgResultHR(err error) uintptr {
	switch err {
	case nil:
		return hresultOK
	case formats.ErrTextureUnsupported:
		return hresultNotImpl
	default:
		return hresultInvalidArg
	}
}

func bindXG(t *LiveTable) {
	var (
		mu        sync.Mutex
		computers = make(map[uintptr]*xgComputerState)
	)

	getComputer := func(this uintptr) *xgComputerState {
		mu.Lock()
		st := computers[this]
		mu.Unlock()
		return st
	}

	// Slot 0 (0x00): AddRef
	cbAddRef := syscall.NewCallback(func(this uintptr) uintptr {
		st := getComputer(this)
		if st == nil {
			return 1
		}
		return uintptr(st.refs.Add(1))
	})

	// Slot 1 (0x08): Release
	cbRelease := syscall.NewCallback(func(this uintptr) uintptr {
		mu.Lock()
		st := computers[this]
		if st == nil {
			mu.Unlock()
			return 0
		}
		left := st.refs.Add(-1)
		if left <= 0 {
			delete(computers, this)
		}
		mu.Unlock()
		if left <= 0 {
			_, _, _ = k32VirtualFree.Call(this, 0, memReleaseFlag)
			return 0
		}
		return uintptr(left)
	})

	// Slot 2 (0x10): GetResourceLayout(this, outLayout 0x1B40 octets)
	// LayoutOut: +0x00 size(u64), +0x08 align(u64), +0x10 mips(u32), +0x14 planes(u32), +0x18 plane[4] (0x6C8), +0x1B38 dim(u32)
	// PlaneOut:  +0x00 usage(u32), +0x08 size(u64), +0x10 slice_size(u64), +0x18 offset(u64), +0x20 align(u64),
	//            +0x28 element_bytes(u32), +0x2C standard_mips(u32), +0x30 tail_mips(u32), +0x38 mips[15] (0x70)
	// MipOut:    +0x00 size(u64), +0x08 offset(u64), +0x10 slice_size(u64), +0x18 pitch_texels(u32), +0x1C pitch_bytes(u32),
	//            +0x20 align(u32), +0x24 padded[3](u32), +0x30 elements[2](u32), +0x38 texels[2](u32),
	//            +0x40 depth_or_array(u32), +0x44 samples(u32), +0x48 swizzle(u32), +0x50 bank_rot[2](u64),
	//            +0x60 slice_depth(u32), +0x64 in_tail(u32), +0x68 tail_position(u32)
	cbGetLayout := syscall.NewCallback(func(this, outPtr uintptr) uintptr {
		if outPtr == 0 {
			return hresultInvalidArg
		}
		st := getComputer(this)
		if st == nil {
			return hresultInvalidArg
		}
		buf := unsafe.Slice((*byte)(osPtr(outPtr)), 0x1B40)
		clear(buf)

		*(*uint64)(osPtr(outPtr + 0x00)) = st.tex.Size
		*(*uint64)(osPtr(outPtr + 0x08)) = st.tex.Alignment
		*(*uint32)(osPtr(outPtr + 0x10)) = st.mips
		*(*uint32)(osPtr(outPtr + 0x14)) = uint32(len(st.tex.Planes))
		*(*uint32)(osPtr(outPtr + 0x1B38)) = st.desc.Dimension

		const allowDS = 2
		isDepth := (st.desc.Flags&allowDS != 0) && (len(st.tex.Planes) > 1 || st.mips == 1)
		threeD := st.desc.Dimension == 4
		arraySize := uint32(st.desc.DepthOrArray)
		if arraySize == 0 {
			arraySize = 1
		}

		for pIdx, p := range st.tex.Planes {
			if pIdx >= 4 {
				break
			}
			l := p.Layout
			pBase := outPtr + 0x18 + uintptr(pIdx)*0x6C8
			usage := uint32(1)
			if p.Stencil {
				usage = 8
			} else if isDepth {
				usage = 7
			}
			*(*uint32)(osPtr(pBase + 0x00)) = usage
			*(*uint64)(osPtr(pBase + 0x08)) = l.Size
			*(*uint64)(osPtr(pBase + 0x10)) = l.SliceSize
			*(*uint64)(osPtr(pBase + 0x18)) = p.Offset
			*(*uint64)(osPtr(pBase + 0x20)) = l.Alignment
			*(*uint32)(osPtr(pBase + 0x28)) = l.Desc.ElementBytes
			*(*uint32)(osPtr(pBase + 0x2C)) = l.FirstTailMip
			*(*uint32)(osPtr(pBase + 0x30)) = st.mips - l.FirstTailMip

			bpe := uint64(l.Desc.ElementBytes)
			blk := l.Desc.Block
			for i, m := range l.Mips {
				if i >= 15 {
					break
				}
				mp := pBase + 0x38 + uintptr(i)*0x70
				texW := uint32(st.desc.Width >> uint(i))
				if texW == 0 {
					texW = 1
				}
				texH := st.desc.Height >> uint(i)
				if texH == 0 {
					texH = 1
				}
				paddedZ := arraySize
				depthOrArr := arraySize
				depthMul := uint64(1)
				if threeD {
					paddedZ = m.DepthPitch
					depthOrArr = m.Depth
					depthMul = uint64(m.DepthPitch)
				}

				sliceBytes := uint64(m.Pitch) * uint64(m.Rows) * bpe
				var mipOff, mipSliceSize, mipSize uint64
				var mipAlign, mipSwz, inTail, tailPos uint32
				if m.Tail == nil {
					mipOff = m.Offset
					mipSliceSize = sliceBytes * uint64(l.Desc.Samples)
					mipSize = mipSliceSize * depthMul
					mipAlign = uint32(l.Alignment)
					mipSwz = uint32(l.Desc.Swizzle)
				} else {
					inTail = 1
					mipAlign = 256
					mipSwz = l.Desc.Swizzle.TailSwizzle()
					if l.Thick {
						mipSliceSize = l.Alignment / uint64(l.Block[2])
						tailPos = m.Tail.X | (m.Tail.Y << 11)
					} else {
						mipOff = uint64(m.Tail.Offset)
						mipSliceSize = sliceBytes
					}
					mipSize = mipSliceSize * depthMul
				}

				*(*uint64)(osPtr(mp + 0x00)) = mipSize
				*(*uint64)(osPtr(mp + 0x08)) = mipOff
				*(*uint64)(osPtr(mp + 0x10)) = mipSliceSize
				*(*uint32)(osPtr(mp + 0x18)) = m.Pitch * blk
				*(*uint32)(osPtr(mp + 0x1C)) = m.Pitch * l.Desc.ElementBytes
				*(*uint32)(osPtr(mp + 0x20)) = mipAlign
				*(*uint32)(osPtr(mp + 0x24)) = m.Pitch
				*(*uint32)(osPtr(mp + 0x28)) = m.Rows
				*(*uint32)(osPtr(mp + 0x2C)) = paddedZ
				*(*uint32)(osPtr(mp + 0x30)) = m.Width
				*(*uint32)(osPtr(mp + 0x34)) = m.Height
				*(*uint32)(osPtr(mp + 0x38)) = texW
				*(*uint32)(osPtr(mp + 0x3C)) = texH
				*(*uint32)(osPtr(mp + 0x40)) = depthOrArr
				*(*uint32)(osPtr(mp + 0x44)) = l.Desc.Samples
				*(*uint32)(osPtr(mp + 0x48)) = mipSwz
				*(*uint32)(osPtr(mp + 0x60)) = l.Block[2]
				*(*uint32)(osPtr(mp + 0x64)) = inTail
				*(*uint32)(osPtr(mp + 0x68)) = tailPos
			}
		}
		return hresultOK
	})

	// Slot 3 (0x18): GetResourceSizeBytes(this) -> uint64
	cbGetSize := syscall.NewCallback(func(this uintptr) uintptr {
		st := getComputer(this)
		if st == nil {
			return 0
		}
		return uintptr(st.tex.Size)
	})

	// Slot 4 (0x20): GetResourceBaseAlignmentBytes(this) -> uint64
	cbGetAlign := syscall.NewCallback(func(this uintptr) uintptr {
		st := getComputer(this)
		if st == nil {
			return 4096
		}
		return uintptr(st.tex.Alignment)
	})

	// Slot 5 (0x28): GetMipLevelOffsetBytes(this, plane, mip) -> uint64
	cbGetMipOffset := syscall.NewCallback(func(this, plane, mip uintptr) uintptr {
		st := getComputer(this)
		if st == nil {
			return 0
		}
		pIdx := int(uint32(plane))
		if pIdx < 0 || pIdx >= len(st.tex.Planes) {
			return 0
		}
		p := st.tex.Planes[pIdx]
		mIdx := int(uint32(mip))
		if mIdx < 0 || mIdx >= len(p.Layout.Mips) {
			return 0
		}
		m := p.Layout.Mips[mIdx]
		if m.Tail != nil {
			return uintptr(p.Offset + uint64(m.Tail.Offset))
		}
		return uintptr(p.Offset + m.Offset)
	})

	// Slot 6 (0x30): GetTexelElementOffsetBytes(this, plane, mip, x, y, slice, sample, outBitOff*) -> uint64
	cbGetTexelOffset := syscall.NewCallback(func(this, plane, mip, x, y, slice, sample, outBitOff uintptr) uintptr {
		if outBitOff >= 0x10000 {
			*(*uint32)(osPtr(outBitOff)) = 0
		}
		st := getComputer(this)
		if st == nil {
			return 0
		}
		pIdx := int(uint32(plane))
		if pIdx < 0 || pIdx >= len(st.tex.Planes) {
			return 0
		}
		p := st.tex.Planes[pIdx]
		xVal := uint32(0xFFFFFFFF)
		if uint64(x) <= 0xFFFFFFFF {
			xVal = uint32(x)
		}
		off, err := p.Layout.Offset(uint32(mip), xVal, uint32(y), uint32(slice))
		if err != nil {
			return 0
		}
		return uintptr(p.Offset + off)
	})

	// Slot 7 (0x38): GetTexelCoordinate (fallback sûr)
	cbGetTexelCoord := syscall.NewCallback(func(this, offsetBytes, plane, mip, outX, outY, outSlice, outSample uintptr) uintptr {
		if outX >= 0x10000 {
			*(*uint32)(osPtr(outX)) = 0
		}
		if outY >= 0x10000 {
			*(*uint32)(osPtr(outY)) = 0
		}
		if outSlice >= 0x10000 {
			*(*uint32)(osPtr(outSlice)) = 0
		}
		if outSample >= 0x10000 {
			*(*uint32)(osPtr(outSample)) = 0
		}
		return hresultNotImpl
	})

	// Helper commun pour CopyIntoSubresource / CopyFromSubresource avec tuilage/détuilage RDNA2 exact.
	prepareCopy := func(st *xgComputerState, plane, subres, rowPitch, depthPitch uint32) (p formats.RDNA2Plane, mip, slice uint32, rp, dp, linLen int, ok bool) {
		if st == nil || int(plane) >= len(st.tex.Planes) || st.mips == 0 {
			return
		}
		p = st.tex.Planes[plane]
		mip = subres % st.mips
		slice = subres / st.mips
		if int(mip) >= len(p.Layout.Mips) {
			return
		}
		m := p.Layout.Mips[mip]
		rowBytes := int(m.Width) * int(p.Layout.Desc.ElementBytes)
		rp = int(rowPitch)
		if rp == 0 {
			rp = rowBytes
		}
		dp = int(depthPitch)
		depths := int(p.Layout.SubresourceDepth(mip))
		if depths < 1 {
			return
		}
		linLen = (depths-1)*dp + (int(m.Height)-1)*rp + rowBytes
		if linLen < rowBytes {
			return
		}
		ok = true
		return
	}

	// Slot 8 (0x40): CopyIntoSubresource(this, tiled, plane, subres, linear, rowPitch, depthPitch)
	cbCopyInto := syscall.NewCallback(func(this, tiledPtr, plane, subres, linearPtr, rowPitch, depthPitch uintptr) uintptr {
		if tiledPtr == 0 || linearPtr == 0 {
			return hresultInvalidArg
		}
		st := getComputer(this)
		p, mip, slice, rp, dp, linLen, ok := prepareCopy(st, uint32(plane), uint32(subres), uint32(rowPitch), uint32(depthPitch))
		if !ok {
			return hresultInvalidArg
		}
		tiled := unsafe.Slice((*byte)(osPtr(tiledPtr+uintptr(p.Offset))), p.Layout.Size)
		linear := unsafe.Slice((*byte)(osPtr(linearPtr)), linLen)
		err := p.Layout.Tile(tiled, mip, slice, linear, rp, dp)
		if err != nil {
			slog.Warn("xg_xs!CopyIntoSubresource échec", "err", err, "w", st.desc.Width, "h", st.desc.Height, "fmt", st.desc.Format, "subres", uint32(subres))
		}
		return xgResultHR(err)
	})

	// Slot 9 (0x48): CopyFromSubresource(this, linear, plane, subres, sample, tiled, rowPitch, depthPitch)
	cbCopyFrom := syscall.NewCallback(func(this, linearPtr, plane, subres, sample, tiledPtr, rowPitch, depthPitch uintptr) uintptr {
		if tiledPtr == 0 || linearPtr == 0 {
			return hresultInvalidArg
		}
		st := getComputer(this)
		p, mip, slice, rp, dp, linLen, ok := prepareCopy(st, uint32(plane), uint32(subres), uint32(rowPitch), uint32(depthPitch))
		if !ok {
			return hresultInvalidArg
		}
		tiled := unsafe.Slice((*byte)(osPtr(tiledPtr+uintptr(p.Offset))), p.Layout.Size)
		linear := unsafe.Slice((*byte)(osPtr(linearPtr)), linLen)
		err := p.Layout.Detile(tiled, mip, slice, linear, rp, dp)
		if err != nil {
			slog.Warn("xg_xs!CopyFromSubresource échec", "err", err, "w", st.desc.Width, "h", st.desc.Height, "fmt", st.desc.Format, "subres", uint32(subres))
		}
		return xgResultHR(err)
	})

	// Slot 10 (0x50): GetResourceTiling(this, tiles, packed, shape, count, first, outTilings)
	// Fidèle à xg_xs.dll (Xbox Series) : uniquement pour modes 2D 64 KiB ; le mip-tail est en tuile 0 !
	cbTiling := syscall.NewCallback(func(this, tilesPtr, packedPtr, shapePtr, countPtr, first, outTilings uintptr) uintptr {
		st := getComputer(this)
		if st == nil {
			return hresultInvalidArg
		}
		const tileBytes uint64 = 64 << 10
		l := st.tex.Planes[0].Layout
		if l.Alignment != tileBytes {
			return hresultFail
		}
		if l.Thick {
			return hresultNotImpl
		}

		standard := l.FirstTailMip
		hasTail := standard < st.mips
		var tailTiles uint64
		switch {
		case standard == 0:
			tailTiles = l.SliceSize / tileBytes
		case hasTail:
			tailTiles = l.Mips[standard-1].Offset / tileBytes
		default:
			tailTiles = 0
		}
		blk := l.Desc.Block

		if tilesPtr != 0 {
			*(*uint32)(osPtr(tilesPtr)) = uint32(l.Size / tileBytes)
		}
		if packedPtr != 0 {
			*(*uint8)(osPtr(packedPtr + 0)) = uint8(standard)
			*(*uint8)(osPtr(packedPtr + 1)) = uint8(st.mips - standard)
			*(*uint16)(osPtr(packedPtr + 2)) = 0
			*(*uint32)(osPtr(packedPtr + 4)) = uint32(tailTiles)
			*(*uint32)(osPtr(packedPtr + 8)) = 0 // Le mip-tail commence toujours à la tuile 0 sur RDNA2 !
		}
		if shapePtr != 0 {
			*(*uint32)(osPtr(shapePtr + 0)) = l.Block[0] * blk
			*(*uint32)(osPtr(shapePtr + 4)) = l.Block[1] * blk
			*(*uint32)(osPtr(shapePtr + 8)) = l.Block[2]
		}
		if countPtr != 0 {
			slices := l.Slices
			if hasTail && slices > 2 {
				slices = 2
			}
			totalEntries := standard * slices
			firstIdx := uint32(first)
			avail := *(*uint32)(osPtr(countPtr))
			var wanted uint32
			if firstIdx < totalEntries {
				wanted = totalEntries - firstIdx
				if avail < wanted {
					wanted = avail
				}
			}
			if outTilings != 0 && standard > 0 {
				for i := uint32(0); i < wanted; i++ {
					entryIdx := firstIdx + i
					sliceIdx := entryIdx / standard
					mipIdx := entryIdx % standard
					p := outTilings + uintptr(i)*12
					if hasTail && sliceIdx > 0 {
						*(*uint32)(osPtr(p + 0)) = 0
						*(*uint16)(osPtr(p + 4)) = 0
						*(*uint16)(osPtr(p + 6)) = 0
						*(*uint32)(osPtr(p + 8)) = 0
					} else {
						m := l.Mips[mipIdx]
						*(*uint32)(osPtr(p + 0)) = m.Pitch / l.Block[0]
						*(*uint16)(osPtr(p + 4)) = uint16(m.Rows / l.Block[1])
						*(*uint16)(osPtr(p + 6)) = 1
						*(*uint32)(osPtr(p + 8)) = uint32((uint64(sliceIdx)*l.SliceSize + m.Offset) / tileBytes)
					}
				}
			}
			*(*uint32)(osPtr(countPtr)) = wanted
		}
		return hresultOK
	})

	// Vtable partagée pour tous les IXGTextureAddressComputer
	proto := NewCOMObject("IXGTextureAddressComputer", 16, map[int]uintptr{
		0:  cbAddRef,
		1:  cbRelease,
		2:  cbGetLayout,
		3:  cbGetSize,
		4:  cbGetAlign,
		5:  cbGetMipOffset,
		6:  cbGetTexelOffset,
		7:  cbGetTexelCoord,
		8:  cbCopyInto,
		9:  cbCopyFrom,
		10: cbTiling,
	})
	sharedVtable := *(*uintptr)(osPtr(proto))

	cbSuggestSwizzle := syscall.NewCallback(func(descPtr, flags, outPtr uintptr) uintptr {
		if descPtr == 0 || outPtr == 0 {
			return hresultInvalidArg
		}
		desc := *(*xgResourceDesc)(osPtr(descPtr))
		*(*uint32)(osPtr(outPtr)) = 0x100 | uint32(xgSuggestSwizzle(desc))
		return hresultOK
	})

	cbCreateComputer := syscall.NewCallback(func(descPtr, outPtr uintptr) uintptr {
		if descPtr == 0 || outPtr == 0 {
			return hresultInvalidArg
		}
		desc := *(*xgResourceDesc)(osPtr(descPtr))
		st, ok := xgBuildComputerState(desc)
		if !ok {
			slog.Warn("xg_xs!XGCreateTextureComputer description refusée",
				"dim", desc.Dimension, "w", desc.Width, "h", desc.Height, "fmt", desc.Format, "layout", desc.Layout)
			return hresultInvalidArg
		}
		mem, _, _ := k32VirtualAlloc.Call(0, 64, 0x3000, 0x04)
		if mem == 0 {
			return hresultOOM
		}
		*(*uintptr)(osPtr(mem)) = sharedVtable
		mu.Lock()
		computers[mem] = st
		mu.Unlock()
		*(*uintptr)(osPtr(outPtr)) = mem
		slog.Debug("xg_xs!XGCreateTextureComputer", "w", desc.Width, "h", desc.Height, "fmt", desc.Format, "size", st.tex.Size)
		return hresultOK
	})

	t.bind("xg_xs.dll", "XGSuggestSwizzleMode", cbSuggestSwizzle)
	t.bind("xg_xs.dll", "XGCreateTextureComputer", cbCreateComputer)
}
