package shader

import (
	"encoding/binary"
	"testing"
)

func TestEmitDXILRDNA2HighVGPRAndBindless(t *testing.T) {
	// Programme RDNA2 PS utilisant v112, v67, EXEC masking, MIMG, VOP3 fma, EXP mrt0 et s_endpgm
	code := make([]byte, 0, 64)
	w := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		code = append(code, b[:]...)
	}
	// VOP1: v_mov_b32 v112, 1.0f
	w((0b0111111 << 25) | (112 << 17) | (0x01 << 9) | 242)
	// VOP2: v_add_f32 v67, v112, v112
	w((0x03 << 25) | (67 << 17) | (112 << 9) | (256 + 112))
	// SOP1: s_and_saveexec_b32 s0, vcc_lo (op=0x24, sdst=0, ssrc0=106)
	w((0b101111101 << 23) | (0 << 16) | (0x24 << 8) | 106)
	// VOP3: v_fma_f32 v0, v67, v112, v112 (op=0x16B, vdst=0)
	w((0b110101 << 26) | (0x16B << 16) | 0)
	w(((256 + 112) << 18) | ((256 + 112) << 9) | (256 + 67))
	// MIMG: image_sample v[4:7], v[0:1], s[4:11] (dmask=0xF, vdata=4, vaddr=0, srsrc=1)
	w((0b111100 << 26) | (0x20 << 18) | (0xF << 8))
	w((1 << 16) | (4 << 8) | 0)
	// EXP mrt0 (target=0, en=0xF, vsrc=4,5,6,7)
	w((0b111110 << 26) | (0 << 4) | 0xF)
	w((7 << 24) | (6 << 16) | (5 << 8) | 4)
	// s_endpgm
	w((0b101111111 << 23) | (0x01 << 16))

	out, err := EmitDXIL(&Container{}, NativeProgram{Stage: StagePS, Code: code})
	if err != nil {
		t.Fatalf("EmitDXIL PS échoué : %v", err)
	}
	if out.UnsupportedOps != 0 {
		t.Fatalf("ops non supportés inattendus dans PS : %v", out.MissingOps)
	}
	if len(out.Bytecode) < 128 || string(out.Bytecode[:4]) != "DXBC" {
		t.Fatalf("conteneur PS DXIL invalide (len=%d)", len(out.Bytecode))
	}
	if len(out.SRVDescriptorSlots) != 1 || out.SRVDescriptorSlots[0] != 1 {
		t.Fatalf("SRVDescriptorSlots = %v, attendu [1]", out.SRVDescriptorSlots)
	}
	t.Logf("RDNA2 PS -> DXIL SM 6.6 pur Go OK : %d/%d ins, %d octets DXBC", out.LoweredInsts, out.TotalInsts, len(out.Bytecode))
}

func TestEmitDXILRDNA2ComputeLDSAndMUBUF(t *testing.T) {
	// Programme RDNA2 CS utilisant DS (LDS write/read), MUBUF (raw buffer store) et s_barrier
	code := make([]byte, 0, 64)
	w := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		code = append(code, b[:]...)
	}
	// VOP1: v_readfirstlane_b32 s4, v0 (op=0x02, vdst=4, src0=256)
	w((0b0111111 << 25) | (4 << 17) | (0x02 << 9) | 256)
	// DS: ds_write_b32 v0, v1 (op=0x0D)
	w((0b110110 << 26) | (0x0D << 18))
	w((1 << 8) | 0)
	// SOPP: s_barrier (op=0x0A)
	w((0b101111111 << 23) | (0x0A << 16))
	// DS: ds_read_b32 v2, v0 (op=0x36, vdst=2, vaddr=0)
	w((0b110110 << 26) | (0x36 << 18))
	w((2 << 24) | 0)
	// MUBUF: buffer_store_dword v2, v0, s[0:3], 0 (op=0x1C)
	w((0b111000 << 26) | (0x1C << 18))
	w((128 << 24) | (0 << 16) | (2 << 8) | 0)
	// s_endpgm
	w((0b101111111 << 23) | (0x01 << 16))

	out, err := EmitDXIL(&Container{}, NativeProgram{Stage: StageCS, Code: code})
	if err != nil {
		t.Fatalf("EmitDXIL CS échoué : %v", err)
	}
	if out.UnsupportedOps != 0 {
		t.Fatalf("ops non supportés inattendus dans CS : %v", out.MissingOps)
	}
	if len(out.Bytecode) < 128 || string(out.Bytecode[:4]) != "DXBC" {
		t.Fatalf("conteneur CS DXIL invalide (len=%d)", len(out.Bytecode))
	}
	t.Logf("RDNA2 CS (LDS + MUBUF + WaveReadLaneFirst) -> DXIL SM 6.6 pur Go OK : %d/%d ins, %d octets DXBC", out.LoweredInsts, out.TotalInsts, len(out.Bytecode))
}

func TestEmitDXILRDNA2CFGLoopAndBranch(t *testing.T) {
	// Programme RDNA2 CS avec vraie boucle (s_cmp_lt_u32 + s_cbranch_scc1 back-edge) + MUBUF store
	code := make([]byte, 0, 64)
	w := func(u uint32) {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], u)
		code = append(code, b[:]...)
	}
	// PC 0:  SOPK s_movk_i32 s4, 0
	w((0b1011 << 28) | (0x00 << 23) | (4 << 16) | 0)
	// PC 4:  VOP1 v_mov_b32 v3, 0
	w((0b0111111 << 25) | (3 << 17) | (0x01 << 9) | 128)
	// PC 8 (loop header): VOP2 v_add_nc_u32 v3, v3, v0
	w((0x25 << 25) | (3 << 17) | (0 << 9) | (256 + 3))
	// PC 12: SOPK s_addk_i32 s4, 1
	w((0b1011 << 28) | (0x0F << 23) | (4 << 16) | 1)
	// PC 16: SOPC s_cmp_lt_u32 s4, 8 (op=0x0A, src0=4, src1=128+8=136)
	w((0b101111110 << 23) | (0x0A << 16) | (136 << 8) | 4)
	// PC 20: SOPP s_cbranch_scc1 -4 (target = 20 + 4 - 16 = 8)
	w((0b101111111 << 23) | (0x05 << 16) | 0xFFFC)
	// PC 24 (exit): MUBUF buffer_store_dword v3, v0, s[0:3], 0 (op=0x1C)
	w((0b111000 << 26) | (0x1C << 18))
	w((128 << 24) | (0 << 16) | (3 << 8) | 0)
	// PC 32: s_endpgm
	w((0b101111111 << 23) | (0x01 << 16))

	out, err := EmitDXIL(&Container{}, NativeProgram{Stage: StageCS, Code: code})
	if err != nil {
		t.Fatalf("EmitDXIL CS Loop échoué : %v", err)
	}
	if out.UnsupportedOps != 0 {
		t.Fatalf("ops non supportés inattendus dans CS Loop : %v", out.MissingOps)
	}
	if len(out.Bytecode) < 128 || string(out.Bytecode[:4]) != "DXBC" {
		t.Fatalf("conteneur CS Loop DXIL invalide (len=%d)", len(out.Bytecode))
	}
	t.Logf("RDNA2 CS Loop CFG+Phi -> DXIL SM 6.6 pur Go OK : %d/%d ins, %d octets DXBC", out.LoweredInsts, out.TotalInsts, len(out.Bytecode))
}
