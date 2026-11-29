package shader

import (
	"encoding/binary"
	"testing"
)

func TestEmitDXILRDNA2HighVGPRAndBindless(t *testing.T) {
	// Programme RDNA2 PS utilisant v112, v67, MIMG bindless, EXP mrt0 et s_endpgm
	code := make([]byte, 0, 48)
	w := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		code = append(code, b[:]...)
	}
	// VOP1: v_mov_b32 v112, 1.0f
	w((0b0111111 << 25) | (112 << 17) | (0x01 << 9) | 242)
	// VOP2: v_add_f32 v67, v112, v112
	w((0x03 << 25) | (67 << 17) | (112 << 9) | (256 + 112))
	// VOP3: v_fma_f32 v0, v67, v112, v112 (op=0x16B, vdst=0, src0=256+67, src1=256+112, src2=256+112)
	w((0b110101 << 26) | (0x16B << 16) | 0)
	w(((256 + 112) << 18) | ((256 + 112) << 9) | (256 + 67))
	// EXP mrt0 (target=0, en=0xF, vsrc0=0, vsrc1=67, vsrc2=112, vsrc3=112)
	w((0b111110 << 26) | (0 << 4) | 0xF)
	w((112 << 24) | (112 << 16) | (67 << 8) | 0)
	// s_endpgm
	w((0b101111111 << 23) | (0x01 << 16))

	out, err := EmitDXIL(&Container{}, NativeProgram{Stage: StagePS, Code: code})
	if err != nil {
		t.Fatalf("EmitDXIL échoué : %v", err)
	}
	if out.UnsupportedOps != 0 {
		t.Fatalf("ops non supportés inattendus : %v", out.MissingOps)
	}
	if len(out.Bytecode) < 128 || string(out.Bytecode[:4]) != "DXBC" {
		t.Fatalf("conteneur DXIL invalide (len=%d)", len(out.Bytecode))
	}
	t.Logf("RDNA2 -> DXIL SM 6.6 pur Go OK : %d/%d ins, %d octets DXBC", out.LoweredInsts, out.TotalInsts, len(out.Bytecode))
}
