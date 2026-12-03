package formats

import (
	"errors"
	"math/bits"
	"sync"
)

// Erreurs retournées par le calculateur de layout RDNA2 (GFX10.3 / Xbox Series).
var (
	ErrTextureInvalid     = errors.New("texture: description invalide")
	ErrTextureUnsupported = errors.New("texture: mode d'adressage non supporté")
	ErrTextureTooSmall    = errors.New("texture: tampon source ou destination trop petit")
)

const (
	rdna2MaxMips   uint32 = 16
	rdna2MaxExtent uint32 = 1 << 14 // 16384 texels max par côté (limite matérielle GFX10)
)

// IsStandard indique un mode de tuilage standard (S).
func (s Swizzle) IsStandard() bool {
	switch s {
	case Swizzle256B_S, Swizzle4KB_S, Swizzle64KB_S, Swizzle64KB_S_T, Swizzle4KB_S_X, Swizzle64KB_S_X:
		return true
	}
	return false
}

// IsDisplay indique un mode de tuilage display (D).
func (s Swizzle) IsDisplay() bool {
	switch s {
	case Swizzle256B_D, Swizzle4KB_D, Swizzle64KB_D, Swizzle64KB_D_T, Swizzle4KB_D_X, Swizzle64KB_D_X:
		return true
	}
	return false
}

// IsZOrder indique le mode profondeur Z-order (SW_64KB_Z_X).
func (s Swizzle) IsZOrder() bool {
	return s == Swizzle64KB_Z_X
}

// TailSwizzle retourne le mode de swizzle rapporté pour les mips situés dans le mip-tail.
func (s Swizzle) TailSwizzle() uint32 {
	switch s {
	case Swizzle256B_D, Swizzle4KB_D, Swizzle64KB_D, Swizzle64KB_D_T, Swizzle4KB_D_X, Swizzle64KB_D_X:
		return uint32(Swizzle256B_D)
	case Swizzle4KB_R_X, Swizzle64KB_R_X:
		return 3
	case Swizzle64KB_Z_X:
		return uint32(s)
	default:
		return uint32(Swizzle256B_S)
	}
}

// DXGIFormatInfo décrit un format DXGI pour le calcul de layout multi-plans RDNA2.
type DXGIFormatInfo struct {
	Bytes   uint32
	Block   uint32
	Stencil bool
}

// LookupDXGIFormat retourne les métriques exactes d'un format DXGI supporté par RDNA2.
func LookupDXGIFormat(dxgi uint32) (DXGIFormatInfo, bool) {
	switch {
	case dxgi >= 1 && dxgi <= 4:
		return DXGIFormatInfo{Bytes: 16, Block: 1}, true
	case dxgi >= 9 && dxgi <= 18:
		return DXGIFormatInfo{Bytes: 8, Block: 1}, true
	case (dxgi >= 19 && dxgi <= 22) || (dxgi >= 44 && dxgi <= 47):
		return DXGIFormatInfo{Bytes: 4, Block: 1, Stencil: true}, true
	case (dxgi >= 23 && dxgi <= 43) || dxgi == 67 || (dxgi >= 87 && dxgi <= 93) || dxgi == 116 || dxgi == 117:
		return DXGIFormatInfo{Bytes: 4, Block: 1}, true
	case (dxgi >= 48 && dxgi <= 59) || dxgi == 85 || dxgi == 86 || dxgi == 115:
		return DXGIFormatInfo{Bytes: 2, Block: 1}, true
	case dxgi >= 118 && dxgi <= 120:
		return DXGIFormatInfo{Bytes: 2, Block: 1, Stencil: true}, true
	case dxgi >= 60 && dxgi <= 65:
		return DXGIFormatInfo{Bytes: 1, Block: 1}, true
	case (dxgi >= 70 && dxgi <= 72) || (dxgi >= 79 && dxgi <= 81):
		return DXGIFormatInfo{Bytes: 8, Block: 4}, true
	case (dxgi >= 73 && dxgi <= 78) || (dxgi >= 82 && dxgi <= 84) || (dxgi >= 94 && dxgi <= 99):
		return DXGIFormatInfo{Bytes: 16, Block: 4}, true
	default:
		return DXGIFormatInfo{}, false
	}
}

// RDNA2Tail décrit la position d'un mip à l'intérieur du bloc de mip-tail.
type RDNA2Tail struct {
	Offset uint32
	X      uint32
	Y      uint32
}

// RDNA2Mip décrit l'emplacement exact d'un niveau de mip dans une tranche de texture RDNA2.
type RDNA2Mip struct {
	Width      uint32
	Height     uint32
	Depth      uint32
	Pitch      uint32
	Rows       uint32
	DepthPitch uint32
	Offset     uint64
	Tail       *RDNA2Tail
}

// RDNA2Layout contient le layout complet d'un plan de texture RDNA2 (addrlib GFX10.3).
type RDNA2Layout struct {
	Desc         TextureDesc
	Block        [3]uint32
	Thick        bool
	Slices       uint32
	SliceSize    uint64
	Size         uint64
	Alignment    uint64
	FirstTailMip uint32
	Mips         []RDNA2Mip
	pattern      *rdna2SwizzlePattern
}

// RDNA2Plane décrit un plan (données, profondeur ou stencil) d'une texture console.
type RDNA2Plane struct {
	Offset  uint64
	Stencil bool
	Layout  *RDNA2Layout
}

// RDNA2TextureDesc décrit une texture D3D12/XG console complète (multi-plans).
type RDNA2TextureDesc struct {
	Dimension    TextureDim
	Width        uint32
	Height       uint32
	DepthOrArray uint32
	Mips         uint32 // 0 = chaîne complète
	Format       uint32 // DXGI_FORMAT
	Samples      uint32
	Swizzle      Swizzle
}

// RDNA2Texture regroupe tous les plans d'une texture console (ex: profondeur + stencil).
type RDNA2Texture struct {
	Planes    []RDNA2Plane
	Size      uint64
	Alignment uint64
}

type rdna2SwizzlePattern [3][]uint32

var (
	rdna2EmptyPattern rdna2SwizzlePattern
	rdna2PatternOnce  [3][3][5]sync.Once
	rdna2PatternCache [3][3][5]rdna2SwizzlePattern
)

// Motifs de micro-tuile 256 octets GFX10 RB+ (AMD addrlib MIT) :
// 0 = thin S, 1 = thin D, 2 = thick 3D S/D, indexés par log2(element_bytes).
var rdna2MicroPatterns = [3][5]string{
	{
		"x0x1x2x3y0y1y2y3",
		"--x0x1x2y0y1y2x3",
		"----x0x1y0y1y2x2",
		"------x0y0y1x1x2",
		"--------y0y1x0x1",
	},
	{
		"x0x1x2y1y0y2x3y3",
		"--x0x1x2y0y1y2x3",
		"----x0x1y0y1x2y2",
		"------x0y0x1x2y1",
		"--------x0y0x1y1",
	},
	{
		"x0x1z0y0z1y1x2z2",
		"--x0z0y0z1y1x1z2",
		"----x0y0z0y1x1z1",
		"------x0z0y0x1z1",
		"--------z0y0x0z1",
	},
}

var (
	rdna2Block256_2D = [5][2]uint32{{16, 16}, {16, 8}, {8, 8}, {8, 4}, {4, 4}}
	rdna2Block256_3D = [5][3]uint32{{8, 4, 8}, {4, 4, 8}, {4, 4, 4}, {4, 2, 4}, {2, 2, 4}}
	rdna2Block1K_3D  = [5][3]uint32{{16, 8, 8}, {8, 8, 8}, {8, 8, 4}, {8, 4, 4}, {4, 4, 4}}
)

func rdna2DivCeil(a, b uint32) uint32 {
	return uint32((uint64(a) + uint64(b) - 1) / uint64(b))
}

func rdna2NextMultiple(a, m uint32) uint32 {
	if m <= 1 {
		return a
	}
	return uint32(((uint64(a) + uint64(m) - 1) / uint64(m)) * uint64(m))
}

func rdna2NextMultiple64(a, m uint64) uint64 {
	if m <= 1 {
		return a
	}
	return ((a + m - 1) / m) * m
}

func rdna2Dim(texels, mip, block uint32) uint32 {
	t := texels >> mip
	if t == 0 {
		t = 1
	}
	return rdna2DivCeil(t, block)
}

func rdna2PaddedDim(texels, mip, block uint32) uint32 {
	if texels == 0 {
		texels = 1
	}
	return rdna2DivCeil(rdna2DivCeil(texels, block), uint32(1)<<mip)
}

func rdna2SpreadBits(bitPositions []uint32) []uint32 {
	n := uint32(1) << len(bitPositions)
	out := make([]uint32, n)
	for c := uint32(0); c < n; c++ {
		var acc uint32
		for i, to := range bitPositions {
			acc += ((c >> uint(i)) & 1) << to
		}
		out[c] = acc
	}
	return out
}

func rdna2BuildPattern(kind int, elemLog2, blockLog2 uint32) rdna2SwizzlePattern {
	var axes [3][]uint32
	micro := rdna2MicroPatterns[kind][elemLog2]
	for bit := uint32(0); bit < 8; bit++ {
		ch := micro[2*bit]
		var axis int
		switch ch {
		case 'x':
			axis = 0
		case 'y':
			axis = 1
		case 'z':
			axis = 2
		default:
			continue
		}
		idx := int(micro[2*bit+1] - '0')
		if len(axes[axis]) <= idx {
			grown := make([]uint32, idx+1)
			copy(grown, axes[axis])
			axes[axis] = grown
		}
		axes[axis][idx] = bit
	}
	var order []int
	if kind == 2 {
		order = []int{1, 0, 2}
	} else {
		order = []int{1, 0}
	}
	for bit := uint32(8); bit < blockLog2; bit++ {
		axis := order[int(bit-8)%len(order)]
		axes[axis] = append(axes[axis], bit)
	}
	return rdna2SwizzlePattern{
		rdna2SpreadBits(axes[0]),
		rdna2SpreadBits(axes[1]),
		rdna2SpreadBits(axes[2]),
	}
}

func rdna2SharedPattern(kind int, elemLog2, blockLog2 uint32) *rdna2SwizzlePattern {
	blockIdx := int((blockLog2 - 8) / 4)
	rdna2PatternOnce[kind][blockIdx][elemLog2].Do(func() {
		rdna2PatternCache[kind][blockIdx][elemLog2] = rdna2BuildPattern(kind, elemLog2, blockLog2)
	})
	return &rdna2PatternCache[kind][blockIdx][elemLog2]
}

// NewRDNA2Layout calcule le layout exact RDNA2 (addrlib GFX10.3) d'un plan de texture.
func NewRDNA2Layout(d TextureDesc) (*RDNA2Layout, error) {
	blockLog2, ok := d.Swizzle.BlockLog2()
	if !ok {
		return nil, ErrTextureInvalid
	}
	isPow2 := func(v uint32) bool { return v != 0 && (v&(v-1)) == 0 }
	sw3DValid := false
	switch d.Swizzle {
	case SwizzleLinear, Swizzle4KB_S, Swizzle64KB_S, Swizzle64KB_S_T, Swizzle4KB_S_X,
		Swizzle64KB_Z_X, Swizzle64KB_S_X, Swizzle64KB_D_X, Swizzle64KB_R_X:
		sw3DValid = true
	}
	valid := d.Width >= 1 && d.Width <= rdna2MaxExtent &&
		d.Height >= 1 && d.Height <= rdna2MaxExtent &&
		d.Depth >= 1 && d.Depth <= rdna2MaxExtent &&
		d.Mips >= 1 && d.Mips <= rdna2MaxMips &&
		isPow2(d.ElementBytes) && d.ElementBytes <= 16 &&
		(d.Block == 1 || d.Block == 4) &&
		isPow2(d.Samples) && d.Samples <= 8 &&
		(d.Samples == 1 || (d.Dimension == Tex2D && d.Mips == 1 && d.Swizzle != SwizzleLinear)) &&
		(d.Dimension != Tex1D || d.Height == 1) &&
		(d.Dimension != Tex3D || sw3DValid)
	if !valid {
		return nil, ErrTextureInvalid
	}
	if blockLog2 == 0 {
		return newRDNA2LinearLayout(d), nil
	}
	return newRDNA2TiledLayout(d, blockLog2), nil
}

func newRDNA2LinearLayout(d TextureDesc) *RDNA2Layout {
	bpe := uint64(d.ElementBytes)
	align := 256 / d.ElementBytes
	threeD := d.Dimension == Tex3D
	mips := make([]RDNA2Mip, d.Mips)
	var offset uint64
	for idx := int(d.Mips) - 1; idx >= 0; idx-- {
		i := uint32(idx)
		h := rdna2PaddedDim(d.Height, i, d.Block)
		pitch := rdna2NextMultiple(rdna2PaddedDim(d.Width, i, d.Block), align)
		depth := uint32(1)
		depthPitch := uint32(1)
		if threeD {
			depth = rdna2Dim(d.Depth, i, 1)
			depthPitch = d.Depth
		}
		mips[idx] = RDNA2Mip{
			Width:      rdna2Dim(d.Width, i, d.Block),
			Height:     rdna2Dim(d.Height, i, d.Block),
			Depth:      depth,
			Pitch:      pitch,
			Rows:       h,
			DepthPitch: depthPitch,
			Offset:     offset,
		}
		offset += uint64(pitch) * uint64(h) * bpe
	}
	return &RDNA2Layout{
		Desc:         d,
		Block:        [3]uint32{align, 1, 1},
		Thick:        false,
		Slices:       d.Depth,
		SliceSize:    offset,
		Size:         offset * uint64(d.Depth),
		Alignment:    256,
		FirstTailMip: d.Mips,
		Mips:         mips,
		pattern:      &rdna2EmptyPattern,
	}
}

func newRDNA2TiledLayout(d TextureDesc, blockLog2 uint32) *RDNA2Layout {
	elemLog2 := uint32(bits.TrailingZeros32(d.ElementBytes))
	bpe := uint64(d.ElementBytes)
	blockBytes := uint64(1) << blockLog2
	thick := d.Dimension == Tex3D && (d.Swizzle.IsStandard() || d.Swizzle.IsDisplay())

	var blk [3]uint32
	if thick {
		amp := (blockLog2 - 10) / 3
		rest := (blockLog2 - 10) % 3
		b := rdna2Block1K_3D[elemLog2]
		var zShift uint32
		if rest != 0 {
			zShift = 1
		}
		blk = [3]uint32{
			b[0] << amp,
			b[1] << (amp + rest/2),
			b[2] << (amp + zShift),
		}
	} else {
		samplesLog2 := uint32(bits.TrailingZeros32(d.Samples))
		elemsLog2 := blockLog2 - elemLog2 - samplesLog2
		var wide uint32
		if (samplesLog2&1) == 0 || (blockLog2&1) != 0 {
			wide = 1
		}
		w := (elemsLog2 + wide) / 2
		blk = [3]uint32{1 << w, 1 << (elemsLog2 - w), 1}
	}

	slices := rdna2NextMultiple(d.Depth, blk[2])
	threeD := d.Dimension == Tex3D
	mipDepth := func(i uint32) uint32 {
		if thick {
			return rdna2PaddedDim(d.Depth, i, 1)
		}
		return 1
	}
	depthOf := func(i uint32) uint32 {
		if threeD {
			return rdna2Dim(d.Depth, i, 1)
		}
		return 1
	}

	mips := make([]RDNA2Mip, 0, d.Mips)
	firstTailMip := d.Mips
	var sliceSize uint64

	if d.Mips == 1 {
		w0 := rdna2Dim(d.Width, 0, d.Block)
		h0 := rdna2Dim(d.Height, 0, d.Block)
		p0 := rdna2NextMultiple(w0, blk[0])
		r0 := rdna2NextMultiple(h0, blk[1])
		dp := uint32(1)
		if threeD {
			dp = slices
		}
		mips = append(mips, RDNA2Mip{
			Width:      w0,
			Height:     h0,
			Depth:      depthOf(0),
			Pitch:      p0,
			Rows:       r0,
			DepthPitch: dp,
			Offset:     0,
		})
		sliceSize = uint64(p0) * uint64(r0) * bpe * uint64(d.Samples)
	} else {
		tailMax := blk
		if thick {
			switch blockLog2 % 3 {
			case 0:
				tailMax[1] >>= 1
			case 1:
				tailMax[0] >>= 1
			default:
				tailMax[2] >>= 1
			}
		} else {
			tailMax[0] >>= 1
		}

		effective := blockLog2
		if thick {
			effective = blockLog2 - (blockLog2-8)/3
		}
		var maxInTail uint32
		switch {
		case effective == 8:
			maxInTail = 0
		case effective >= 9 && effective <= 11:
			maxInTail = 1 + (1 << (effective - 9))
		default:
			maxInTail = effective - 4
		}

		fixed := tailMax
		if d.Swizzle.IsZOrder() && elemLog2 <= 1 {
			b := rdna2Block256_2D[elemLog2]
			fixed[0] /= b[0] / rdna2Block256_2D[2][0]
			fixed[1] /= b[1] / rdna2Block256_2D[2][1]
		}

		sizes := make([]uint64, 0, d.Mips)
		for i := uint32(0); i < d.Mips; i++ {
			w := rdna2PaddedDim(d.Width, i, d.Block)
			h := rdna2PaddedDim(d.Height, i, d.Block)
			if w <= fixed[0] && h <= fixed[1] && d.Mips-i <= maxInTail {
				firstTailMip = i
				sliceSize += blockBytes / uint64(blk[2])
				break
			}
			pitch := rdna2NextMultiple(w, blk[0])
			rows := rdna2NextMultiple(h, blk[1])
			depth := rdna2NextMultiple(mipDepth(i), blk[2])
			one := uint64(pitch) * uint64(rows) * bpe
			sliceSize += one
			sizes = append(sizes, one*uint64(blk[2]))
			dp := uint32(1)
			if threeD {
				dp = depth
			}
			mips = append(mips, RDNA2Mip{
				Width:      rdna2Dim(d.Width, i, d.Block),
				Height:     rdna2Dim(d.Height, i, d.Block),
				Depth:      depthOf(i),
				Pitch:      pitch,
				Rows:       rows,
				DepthPitch: dp,
				Offset:     0,
			})
		}

		// Mips standards placés du plus petit au plus grand, juste après le bloc de tail (offset 0).
		var offset uint64
		if firstTailMip < d.Mips {
			offset = blockBytes
		}
		for i := int(firstTailMip) - 1; i >= 0; i-- {
			mips[i].Offset = offset
			offset += sizes[i]
		}

		var micro [2]uint32
		if thick {
			b := rdna2Block256_3D[elemLog2]
			micro = [2]uint32{b[0], b[1]}
		} else {
			micro = rdna2Block256_2D[elemLog2]
		}
		pitch, rows := tailMax[0], tailMax[1]
		for i := firstTailMip; i < d.Mips; i++ {
			m := maxInTail - 1 - (i - firstTailMip)
			var tailOff uint32
			if m > 6 {
				tailOff = 16 << m
			} else {
				tailOff = m << 8
			}
			extractBits := func(from uint32) uint32 {
				var sum uint32
				for b := uint32(0); b < 6; b++ {
					sum += ((tailOff >> (from + 2*b)) & 1) << b
				}
				return sum
			}
			x, y := extractBits(9), extractBits(8)
			if (blockLog2 & 1) != 0 {
				x, y = y, x
				if (elemLog2 & 1) != 0 {
					y = (y << 1) | (x & 1)
					x >>= 1
				}
			}
			dp := uint32(1)
			if thick {
				dp = rdna2NextMultiple(mipDepth(i), rdna2Block256_3D[elemLog2][2])
			}
			mips = append(mips, RDNA2Mip{
				Width:      rdna2Dim(d.Width, i, d.Block),
				Height:     rdna2Dim(d.Height, i, d.Block),
				Depth:      depthOf(i),
				Pitch:      pitch,
				Rows:       rows,
				DepthPitch: dp,
				Offset:     0,
				Tail: &RDNA2Tail{
					Offset: tailOff,
					X:      x * micro[0],
					Y:      y * micro[1],
				},
			})
			pitch >>= 1
			if pitch < micro[0] {
				pitch = micro[0]
			}
			rows >>= 1
			if rows < micro[1] {
				rows = micro[1]
			}
		}
	}

	slab := uint64(1)
	if thick {
		slab = uint64(blk[2])
	}
	sliceSize *= slab
	slices /= blk[2]

	pat := &rdna2EmptyPattern
	if !d.Swizzle.IsXOR() && d.Samples == 1 {
		kind := 0
		if thick {
			kind = 2
		} else if d.Swizzle.IsDisplay() {
			kind = 1
		}
		pat = rdna2SharedPattern(kind, elemLog2, blockLog2)
	}

	return &RDNA2Layout{
		Desc:         d,
		Block:        blk,
		Thick:        thick,
		Slices:       slices,
		SliceSize:    sliceSize,
		Size:         sliceSize * uint64(slices),
		Alignment:    blockBytes,
		FirstTailMip: firstTailMip,
		Mips:         mips,
		pattern:      pat,
	}
}

// Addressable indique si Offset / Tile / Detile sont supportés pour ce layout.
func (l *RDNA2Layout) Addressable() bool {
	return l.Desc.Swizzle == SwizzleLinear || len(l.pattern[0]) > 0
}

func (l *RDNA2Layout) splitSlice(z uint32) (uint32, uint32) {
	if l.Thick {
		return z / l.Block[2], z % l.Block[2]
	}
	return z, 0
}

func (l *RDNA2Layout) rowOffset(m *RDNA2Mip, y, z uint32) uint64 {
	bw, bh := l.Block[0], l.Block[1]
	log2 := uint(bits.TrailingZeros64(l.Alignment))
	if m.Tail != nil {
		y += m.Tail.Y
	}
	blocks := uint64(y/bh) * uint64(m.Pitch/bw)
	return (blocks << log2) + uint64(l.pattern[1][y%bh]|l.pattern[2][z])
}

func (l *RDNA2Layout) colOffset(m *RDNA2Mip, x uint32) uint64 {
	bw := l.Block[0]
	log2 := uint(bits.TrailingZeros64(l.Alignment))
	if m.Tail != nil {
		x += m.Tail.X
	}
	return (uint64(x/bw) << log2) + uint64(l.pattern[0][x%bw])
}

// Offset retourne l'offset en octets dans le plan pour l'élément (x, y) du mip et de la tranche z.
func (l *RDNA2Layout) Offset(mip, x, y, z uint32) (uint64, error) {
	if int(mip) >= len(l.Mips) {
		return 0, ErrTextureInvalid
	}
	m := &l.Mips[mip]
	depth := l.Slices
	if l.Desc.Dimension == Tex3D {
		depth = m.Depth
	}
	if x >= m.Width || y >= m.Height || z >= depth {
		return 0, ErrTextureInvalid
	}
	if !l.Addressable() {
		return 0, ErrTextureUnsupported
	}
	slice, innerZ := l.splitSlice(z)
	base := uint64(slice)*l.SliceSize + m.Offset
	if l.Desc.Swizzle == SwizzleLinear {
		row := uint64(y)*uint64(m.Pitch) + uint64(x)
		return base + row*uint64(l.Desc.ElementBytes), nil
	}
	return base + l.rowOffset(m, y, innerZ) + l.colOffset(m, x), nil
}

// SubresourceDepth retourne le nombre de tranches Z d'un sous-ressource (mip.Depth en 3D, 1 sinon).
func (l *RDNA2Layout) SubresourceDepth(mip uint32) uint32 {
	if int(mip) >= len(l.Mips) {
		return 0
	}
	return l.Mips[mip].Depth
}

type rdna2CopyRun struct {
	tiled  int
	linear int
	length int
}

func (l *RDNA2Layout) walk(tiledLen int, mip, slice uint32, linearLen, rowPitch, depthPitch int, fn func(tiledOff, linearOff, n int)) error {
	if int(mip) >= len(l.Mips) {
		return ErrTextureInvalid
	}
	m := &l.Mips[mip]
	depth := m.Depth
	first := slice
	if l.Desc.Dimension == Tex3D {
		if slice != 0 {
			return ErrTextureInvalid
		}
		first = 0
	}
	if first >= l.Slices {
		return ErrTextureInvalid
	}
	if !l.Addressable() {
		return ErrTextureUnsupported
	}
	n := int(l.Desc.ElementBytes)
	rowBytes := int(m.Width) * n
	if rowPitch < rowBytes || rowPitch < 0 || depthPitch < 0 {
		return ErrTextureTooSmall
	}
	// Vérification anti-débordement stricte (uint64)
	sliceBytesU64 := uint64(m.Height-1)*uint64(rowPitch) + uint64(rowBytes)
	if depth > 1 && uint64(depthPitch) < sliceBytesU64 {
		return ErrTextureTooSmall
	}
	needU64 := uint64(depth-1)*uint64(depthPitch) + sliceBytesU64
	if uint64(tiledLen) < l.Size || uint64(linearLen) < needU64 {
		return ErrTextureTooSmall
	}

	isLinear := l.Desc.Swizzle == SwizzleLinear
	var runs []rdna2CopyRun
	if !isLinear {
		firstLin := 0
		firstTil := int(l.colOffset(m, 0))
		for x := uint32(1); x < m.Width; x++ {
			off := int(l.colOffset(m, x))
			at := int(x) * n
			if off != firstTil+(at-firstLin) {
				runs = append(runs, rdna2CopyRun{tiled: firstTil, linear: firstLin, length: at - firstLin})
				firstTil = off
				firstLin = at
			}
		}
		runs = append(runs, rdna2CopyRun{tiled: firstTil, linear: firstLin, length: rowBytes - firstLin})
	}

	for z := uint32(0); z < depth; z++ {
		s, inner := l.splitSlice(first + z)
		base := uint64(s)*l.SliceSize + m.Offset
		for y := uint32(0); y < m.Height; y++ {
			linRow := int(z)*depthPitch + int(y)*rowPitch
			if isLinear {
				tilRow := int(base + uint64(y)*uint64(m.Pitch)*uint64(n))
				fn(tilRow, linRow, rowBytes)
			} else {
				tilRow := int(base + l.rowOffset(m, y, inner))
				for _, r := range runs {
					fn(tilRow+r.tiled, linRow+r.linear, r.length)
				}
			}
		}
	}
	return nil
}

// Detile copie un sous-ressource depuis la mémoire tuilée RDNA2 vers un tampon linéaire.
func (l *RDNA2Layout) Detile(tiled []byte, mip, slice uint32, linear []byte, rowPitch, depthPitch int) error {
	return l.walk(len(tiled), mip, slice, len(linear), rowPitch, depthPitch, func(t, lin, n int) {
		copy(linear[lin:lin+n], tiled[t:t+n])
	})
}

// Tile copie un sous-ressource depuis un tampon linéaire vers la mémoire tuilée RDNA2.
func (l *RDNA2Layout) Tile(tiled []byte, mip, slice uint32, linear []byte, rowPitch, depthPitch int) error {
	return l.walk(len(tiled), mip, slice, len(linear), rowPitch, depthPitch, func(t, lin, n int) {
		copy(tiled[t:t+n], linear[lin:lin+n])
	})
}

// NewRDNA2Texture construit tous les plans (données, et stencil si applicable) d'une texture console.
func NewRDNA2Texture(desc RDNA2TextureDesc) (*RDNA2Texture, error) {
	f, ok := LookupDXGIFormat(desc.Format)
	if !ok {
		return nil, ErrTextureInvalid
	}
	depth3D := uint32(1)
	if desc.Dimension == Tex3D {
		depth3D = desc.DepthOrArray
	}
	mips := desc.Mips
	if mips == 0 {
		m := desc.Width
		if desc.Height > m {
			m = desc.Height
		}
		if depth3D > m {
			m = depth3D
		}
		if m < 1 {
			m = 1
		}
		mips = uint32(32 - bits.LeadingZeros32(m))
	}
	samples := desc.Samples
	if samples == 0 {
		samples = 1
	}
	makePlaneDesc := func(elemBytes uint32) TextureDesc {
		return TextureDesc{
			Dimension:    desc.Dimension,
			Width:        desc.Width,
			Height:       desc.Height,
			Depth:        desc.DepthOrArray,
			Mips:         mips,
			ElementBytes: elemBytes,
			Block:        f.Block,
			Samples:      samples,
			Swizzle:      desc.Swizzle,
		}
	}

	p0Layout, err := NewRDNA2Layout(makePlaneDesc(f.Bytes))
	if err != nil {
		return nil, err
	}
	planes := []RDNA2Plane{{Offset: 0, Stencil: false, Layout: p0Layout}}
	if f.Stencil {
		stLayout, err := NewRDNA2Layout(makePlaneDesc(1))
		if err != nil {
			return nil, err
		}
		stOff := rdna2NextMultiple64(p0Layout.Size, stLayout.Alignment)
		planes = append(planes, RDNA2Plane{Offset: stOff, Stencil: true, Layout: stLayout})
	}
	last := planes[len(planes)-1]
	totalSize := last.Offset + last.Layout.Size
	maxAlign := uint64(1)
	for _, p := range planes {
		if p.Layout.Alignment > maxAlign {
			maxAlign = p.Layout.Alignment
		}
	}
	return &RDNA2Texture{
		Planes:    planes,
		Size:      totalSize,
		Alignment: maxAlign,
	}, nil
}
