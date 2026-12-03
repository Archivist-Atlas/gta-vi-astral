package formats

import (
	"encoding/binary"
	"testing"
)

func TestRDNA2LayoutsMatchAddrlibFNV1a(t *testing.T) {
	// 21 vecteurs exacts issus d'AMD addrlib (Mesa GFX10.3 Navi 21, sans pipe-bank XOR) :
	// vérifie taille totale, firstTailMip et hash FNV-1a de l'adresse de chaque élément.
	type vec struct {
		swizzle   Swizzle
		dim       TextureDim
		elemBytes uint32
		block     uint32
		extent    [3]uint32
		mips      uint32
		wantSize  uint64
		wantTail  uint32
		wantHash  uint64
	}
	cases := []vec{
		{Swizzle256B_S, Tex2D, 1, 1, [3]uint32{83, 31, 1}, 6, 5120, 6, 0x435e9cad96ffdd81},
		{Swizzle256B_D, Tex2D, 16, 4, [3]uint32{109, 71, 1}, 6, 13824, 6, 0xbc2bb84fc5287cb3},
		{Swizzle4KB_S, Tex2D, 8, 1, [3]uint32{250, 175, 1}, 8, 495616, 4, 0x1e8772404dcdc56e},
		{Swizzle4KB_S, Tex2D, 16, 1, [3]uint32{70, 70, 3}, 4, 479232, 4, 0xf9486d1d511cd75c},
		{Swizzle4KB_D, Tex2D, 1, 1, [3]uint32{33, 17, 1}, 6, 8192, 1, 0xaae10e3f15a1892e},
		{Swizzle64KB_S, Tex2D, 2, 1, [3]uint32{40, 9, 1}, 3, 65536, 0, 0xf7a37fe641c2d565},
		{Swizzle64KB_S, Tex2D, 4, 1, [3]uint32{100, 60, 6}, 7, 786432, 1, 0xe6b750a0b65e09a3},
		{Swizzle64KB_S, Tex2D, 8, 1, [3]uint32{65, 33, 1}, 7, 131072, 1, 0xdf0a7ddb9b9341ee},
		{Swizzle64KB_D, Tex2D, 16, 4, [3]uint32{256, 256, 1}, 9, 131072, 1, 0xe569763003d83e28},
		{Swizzle64KB_D, Tex2D, 4, 1, [3]uint32{100, 60, 1}, 7, 131072, 1, 0xb1db1641adaf77a6},
		{Swizzle64KB_D, Tex2D, 1, 1, [3]uint32{255, 129, 2}, 8, 262144, 1, 0xd70642f59a015115},
		{SwizzleLinear, Tex2D, 4, 1, [3]uint32{30, 20, 1}, 5, 10240, 5, 0x819a9c1281e640f2},
		{SwizzleLinear, Tex2D, 2, 1, [3]uint32{17, 9, 3}, 5, 15360, 5, 0xbf1a74f17803df62},
		{SwizzleLinear, Tex1D, 4, 1, [3]uint32{1000, 1, 1}, 10, 9216, 10, 0xd37ef9aca5decab4},
		{Swizzle4KB_S, Tex3D, 4, 1, [3]uint32{64, 32, 16}, 7, 188416, 3, 0xf06bd42a718390e6},
		{Swizzle4KB_S, Tex3D, 4, 1, [3]uint32{4, 4, 16}, 5, 8192, 0, 0xbf87001bad72d375},
		{Swizzle4KB_S, Tex3D, 1, 1, [3]uint32{1, 1, 17}, 2, 8192, 0, 0xcdf44ee333e5e03d},
		{Swizzle64KB_S, Tex3D, 4, 1, [3]uint32{16, 16, 64}, 4, 262144, 0, 0x5d1aa7afc371e8e5},
		{Swizzle64KB_S, Tex3D, 1, 1, [3]uint32{8, 8, 128}, 4, 262144, 0, 0x8fecf01065426225},
		{Swizzle64KB_S, Tex3D, 16, 1, [3]uint32{33, 17, 40}, 6, 1966080, 3, 0xec9cfd44b89c2fd5},
		{SwizzleLinear, Tex3D, 4, 1, [3]uint32{9, 7, 5}, 3, 16640, 3, 0x6d5b351d4a3d7b5a},
	}

	var le [8]byte
	for idx, tc := range cases {
		d := TextureDesc{
			Dimension:    tc.dim,
			Width:        tc.extent[0],
			Height:       tc.extent[1],
			Depth:        tc.extent[2],
			Mips:         tc.mips,
			ElementBytes: tc.elemBytes,
			Block:        tc.block,
			Samples:      1,
			Swizzle:      tc.swizzle,
		}
		l, err := NewRDNA2Layout(d)
		if err != nil {
			t.Fatalf("case %d (%+v): err=%v", idx, d, err)
		}
		h := uint64(0xcbf29ce484222325)
		for mip, m := range l.Mips {
			slices := tc.extent[2]
			if tc.dim == Tex3D {
				slices = m.Depth
			}
			for z := uint32(0); z < slices; z++ {
				for y := uint32(0); y < m.Height; y++ {
					for x := uint32(0); x < m.Width; x++ {
						off, err := l.Offset(uint32(mip), x, y, z)
						if err != nil {
							t.Fatalf("case %d mip %d (%d,%d,%d): %v", idx, mip, x, y, z, err)
						}
						binary.LittleEndian.PutUint64(le[:], off)
						for _, b := range le {
							h = (h ^ uint64(b)) * 0x100000001b3
						}
					}
				}
			}
		}
		if l.Size != tc.wantSize || l.FirstTailMip != tc.wantTail || h != tc.wantHash {
			t.Fatalf("case %d (%+v): got=(size=%d tail=%d hash=0x%016x), want=(size=%d tail=%d hash=0x%016x)",
				idx, d, l.Size, l.FirstTailMip, h, tc.wantSize, tc.wantTail, tc.wantHash)
		}
	}
}

func TestRDNA2MipTailFirstAndRoundTrip(t *testing.T) {
	// 256x256 BC7 chaîne complète (9 mips) en SW_64KB_D : tail en tuile 0 (offset 0), mip 0 en tuile 1 (offset 65536).
	tex, err := NewRDNA2Texture(RDNA2TextureDesc{
		Dimension:    Tex2D,
		Width:        256,
		Height:       256,
		DepthOrArray: 1,
		Mips:         0,
		Format:       98, // BC7_UNORM
		Samples:      1,
		Swizzle:      Swizzle64KB_D,
	})
	if err != nil {
		t.Fatalf("NewRDNA2Texture: %v", err)
	}
	if tex.Size != 131072 || tex.Alignment != 65536 || len(tex.Planes) != 1 {
		t.Fatalf("got size=%d align=%d planes=%d", tex.Size, tex.Alignment, len(tex.Planes))
	}
	l := tex.Planes[0].Layout
	if l.FirstTailMip != 1 || len(l.Mips) != 9 || l.Mips[0].Offset != 65536 {
		t.Fatalf("unexpected mip layout: firstTail=%d n=%d mip0Off=%d", l.FirstTailMip, len(l.Mips), l.Mips[0].Offset)
	}
	if l.Mips[1].Tail == nil || l.Mips[1].Tail.Offset != 32768 || l.Mips[1].Tail.X != 32 || l.Mips[1].Tail.Y != 0 {
		t.Fatalf("unexpected mip1 tail: %+v", l.Mips[1].Tail)
	}

	tiled := make([]byte, tex.Size)
	for mip := uint32(0); mip < 9; mip++ {
		m := l.Mips[mip]
		row := int(m.Width) * 16
		linear := make([]byte, row*int(m.Height))
		for i := range linear {
			linear[i] = byte(i ^ int(mip)*17)
		}
		if err := l.Tile(tiled, mip, 0, linear, row, 0); err != nil {
			t.Fatalf("Tile mip %d: %v", mip, err)
		}
		back := make([]byte, len(linear))
		if err := l.Detile(tiled, mip, 0, back, row, 0); err != nil {
			t.Fatalf("Detile mip %d: %v", mip, err)
		}
		for i := range linear {
			if back[i] != linear[i] {
				t.Fatalf("round-trip mismatch mip %d byte %d: got 0x%02x want 0x%02x", mip, i, back[i], linear[i])
			}
		}
	}
}

func TestRDNA2DepthStencilTwoPlanes(t *testing.T) {
	tex, err := NewRDNA2Texture(RDNA2TextureDesc{
		Dimension:    Tex2D,
		Width:        1920,
		Height:       1080,
		DepthOrArray: 1,
		Mips:         1,
		Format:       20, // D32_FLOAT_S8X24_UINT
		Samples:      1,
		Swizzle:      Swizzle64KB_Z_X,
	})
	if err != nil {
		t.Fatalf("NewRDNA2Texture D32S8: %v", err)
	}
	if len(tex.Planes) != 2 {
		t.Fatalf("expected 2 planes, got %d", len(tex.Planes))
	}
	if tex.Planes[0].Layout.Size != 1920*1152*4 {
		t.Fatalf("depth size: got %d want %d", tex.Planes[0].Layout.Size, 1920*1152*4)
	}
	if tex.Planes[1].Offset != tex.Planes[0].Layout.Size || tex.Planes[1].Layout.Size != 2048*1280 {
		t.Fatalf("stencil plane mismatch: off=%d size=%d", tex.Planes[1].Offset, tex.Planes[1].Layout.Size)
	}
}
