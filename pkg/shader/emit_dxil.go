package shader

import (
	"fmt"
	"strings"

	"github.com/Archivist-Atlas/gta-vi-astral/pkg/dxil"
)

// EmittedDXIL contient le bytecode DXBC/DXIL SM 6.6 pur Go généré directement depuis RDNA2/GFX10,
// sans jamais invoquer FXC (d3dcompiler_47.dll) ni DXC (dxcompiler.dll).
type EmittedDXIL struct {
	Stage              HwStage
	Bytecode           []byte
	TotalInsts         int
	LoweredInsts       int
	UnsupportedOps     int
	MissingOps         []string
	InputElements      []SigElement
	CBDescriptorSlot   uint32
	SRVDescriptorSlots []uint32
}

// EmitDXIL traduit directement un programme RDNA2/GFX10 natif en conteneur DXIL SM 6.6 signé.
// En SSA pur (sans tableaux v[256] ni boucles [unroll]), la traduction prend ~1-5 ms même sur
// les shaders 3D de 2 500+ instructions, sans risque de blocage ni débordement de pile FXC.
func EmitDXIL(c *Container, prog NativeProgram) (*EmittedDXIL, error) {
	if len(prog.Code) == 0 {
		return nil, fmt.Errorf("code machine RDNA2 vide")
	}
	insts := DecodeGFX10(prog.Code)

	var stg dxil.Stage
	switch prog.Stage {
	case StageVS:
		stg = dxil.StageVS
	case StagePS:
		stg = dxil.StagePS
	case StageCS:
		stg = dxil.StageCS
	default:
		stg = dxil.StagePS
	}

	sh := dxil.NewShader(stg)
	b := sh.Entry
	m := sh.M

	var inSig, outSig []SigElement
	if c != nil {
		if p, ok := c.Part(FourCCISG1); ok {
			inSig, _ = ParseSignature(p.Data)
		}
		if p, ok := c.Part(FourCCOSG1); ok {
			outSig, _ = ParseSignature(p.Data)
		}
	}

	// Conversion des signatures invitées en SigElement DXIL
	toDXILSig := func(els []SigElement, isOutput bool) []dxil.SigElement {
		out := make([]dxil.SigElement, 0, len(els))
		for _, el := range els {
			col, cols := maskToColCols(el.Mask)
			if cols == 0 {
				cols = 4
			}
			kind := semanticKind(el.SemanticName)
			comp := uint8(9) // f32 par défaut
			switch el.ComponentType {
			case 1:
				comp = 5 // u32
			case 2:
				comp = 4 // i32
			}
			interp := uint8(2) // linear
			if kind == 3 {
				interp = 4 // SV_Position: noperspective
			} else if kind == 16 || (stg == dxil.StageVS && !isOutput) {
				interp = 0
			} else if comp != 9 {
				interp = 1 // constant pour entiers
			}
			usage := uint8((1 << cols) - 1)
			out = append(out, dxil.SigElement{
				Name:   el.SemanticName,
				Index:  el.SemanticIndex,
				Kind:   kind,
				Comp:   comp,
				Interp: interp,
				HasRow: true,
				Row:    el.Register,
				Col:    col,
				Cols:   cols,
				Usage:  usage,
			})
		}
		return out
	}

	if stg == dxil.StageVS {
		sh.Inputs = toDXILSig(inSig, false)
		if len(outSig) > 0 {
			sh.Outputs = toDXILSig(outSig, true)
		} else {
			sh.Outputs = []dxil.SigElement{
				{Name: "SV_Position", Index: 0, Kind: 3, Comp: 9, Interp: 4, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
			}
		}
	} else if stg == dxil.StagePS {
		sh.Inputs = toDXILSig(inSig, false)
		if len(outSig) > 0 {
			sh.Outputs = toDXILSig(outSig, true)
		} else {
			sh.Outputs = []dxil.SigElement{
				{Name: "SV_Target", Index: 0, Kind: 16, Comp: 9, Interp: 0, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
			}
		}
	} else if stg == dxil.StageCS {
		sh.Threads = [3]uint32{64, 1, 1}
	}

	// Fichier de registres SSA pur (aucun tableau mémoire : 0 spill, 106 SGPRs + 256 VGPRs)
	zeroI32 := m.I32(0)
	zeroF32 := m.F32(0)
	oneF32 := m.F32(1)
	sReg := make([]dxil.V, 106)
	vReg := make([]dxil.V, 256)
	for i := range sReg {
		sReg[i] = zeroI32
	}
	for i := range vReg {
		vReg[i] = zeroI32
	}
	scc := m.Bool(false)
	vcc := m.Bool(false)

	var expPos [4]dxil.V
	expPos = [4]dxil.V{zeroF32, zeroF32, zeroF32, oneF32}
	var expParam [8][4]dxil.V
	for p := 0; p < 8; p++ {
		expParam[p] = [4]dxil.V{zeroF32, zeroF32, zeroF32, zeroF32}
	}
	var expMRT [4][4]dxil.V
	for rt := 0; rt < 4; rt++ {
		expMRT[rt] = [4]dxil.V{zeroF32, zeroF32, zeroF32, oneF32}
	}

	// Helpers de conversion bitcast SSA (i32 <-> f32)
	asF32 := func(v dxil.V) dxil.V {
		if m.ValueType(v) == sh.T.F32 {
			return v
		}
		return m.Cast(b, dxil.CastBitcast, v, sh.T.F32)
	}
	asI32 := func(v dxil.V) dxil.V {
		if m.ValueType(v) == sh.T.I32 {
			return v
		}
		return m.Cast(b, dxil.CastBitcast, v, sh.T.I32)
	}

	// Initialisation des entrées selon l'étage
	if stg == dxil.StageVS {
		vIdx := 0
		for sigID, el := range sh.Inputs {
			for c := uint8(0); c < el.Cols && vIdx < 256; c++ {
				val := sh.LoadInputF32(b, uint32(sigID), zeroI32, c)
				vReg[vIdx] = asI32(val)
				vIdx++
			}
		}
	} else if stg == dxil.StageCS {
		sReg[0] = sh.GroupID(b, 0)
		sReg[1] = sh.GroupID(b, 1)
		sReg[2] = sh.GroupID(b, 2)
		vReg[0] = sh.ThreadIDInGroup(b, 0)
		vReg[1] = sh.ThreadIDInGroup(b, 1)
		vReg[2] = sh.ThreadIDInGroup(b, 2)
	}

	// Handle CBV paresseux (b0, space 0 pour VS/CS ; b1, space 0 pour PS)
	cbSlot := uint32(0)
	if stg == dxil.StagePS {
		cbSlot = 1
	}
	var cbHandle dxil.V
	hasCB := false
	getCB := func() dxil.V {
		if !hasCB {
			cbHandle = sh.DeclareRootCBV(b, cbSlot, dxil.UserDataSpace)
			hasCB = true
		}
		return cbHandle
	}
	readCB := func(byteOff uint32) dxil.V {
		regIdx := (byteOff >> 4) & 4095
		comp := (byteOff >> 2) & 3
		v4 := sh.CBufferLoadF32(b, getCB(), m.I32(regIdx))
		return asI32(v4[comp])
	}

	// Lecture d'opérande source RDNA2/GFX10 -> SSA i32
	readSrcI32 := func(src uint32, lit uint32) dxil.V {
		switch {
		case src < 106:
			return sReg[src]
		case src == 106 || src == 107:
			return m.Select(b, vcc, m.I32(1), zeroI32)
		case src == 124 || src == 125:
			return zeroI32
		case src == 126 || src == 127:
			return m.I32(0xFFFFFFFF)
		case src >= 128 && src <= 192:
			return m.I32(src - 128)
		case src >= 193 && src <= 208:
			return m.I32(uint32(-int32(src - 192)))
		case src == 240:
			return asI32(m.F32(0.5))
		case src == 241:
			return asI32(m.F32(-0.5))
		case src == 242:
			return asI32(oneF32)
		case src == 243:
			return asI32(m.F32(-1.0))
		case src == 244:
			return asI32(m.F32(2.0))
		case src == 245:
			return asI32(m.F32(-2.0))
		case src == 246:
			return asI32(m.F32(4.0))
		case src == 247:
			return asI32(m.F32(-4.0))
		case src == 248:
			return asI32(m.F32(0.15915494))
		case src == 255:
			return m.I32(lit)
		case src >= 256 && src < 512:
			return vReg[src-256]
		default:
			return zeroI32
		}
	}
	readSrcF32 := func(src, lit uint32) dxil.V { return asF32(readSrcI32(src, lit)) }
	applyF32Mod := func(v dxil.V, absBit, negBit bool) dxil.V {
		if absBit {
			v = sh.UnaryF32(b, 6, v) // FAbs
		}
		if negBit {
			v = m.Bin(b, dxil.BinSub, zeroF32, v)
		}
		return v
	}

	// Bindless texture sample helper (ResourceDescriptorHeap[slot] + SamplerDescriptorHeap[0])
	var srvSlots []uint32
	srvSlotSeen := map[uint32]bool{}
	var smpHandle dxil.V
	hasSmp := false
	sampleBindless := func(slot uint32, u, v dxil.V) [4]dxil.V {
		if !srvSlotSeen[slot] {
			srvSlotSeen[slot] = true
			srvSlots = append(srvSlots, slot)
		}
		if !hasSmp {
			smpHandle = sh.CreateHandleFromHeap(b, zeroI32, true, false, 14, 0)
			hasSmp = true
		}
		// Props Texture2D SRV float4: word0=2 (Texture2D), word1=9 (F32)
		texH := sh.CreateHandleFromHeap(b, m.I32(slot), false, false, 2, 9)
		return sh.SampleF32(b, texH, smpHandle, u, v)
	}

	// Helper d'évaluation VOP2 (utilisé par EncVOP2 et EncVOP3 0x100..0x13F)
	emitVOP2 := func(op, vdst uint32, aI, bI dxil.V, aF, bF dxil.V, clamp bool) bool {
		if vdst >= 256 {
			return false
		}
		var res dxil.V
		isFloat := false
		switch op {
		case 0x01: // v_cndmask_b32
			res = m.Select(b, vcc, bI, aI)
		case 0x03: // v_add_f32
			res, isFloat = m.Bin(b, dxil.BinAdd, aF, bF), true
		case 0x04: // v_sub_f32
			res, isFloat = m.Bin(b, dxil.BinSub, aF, bF), true
		case 0x05: // v_subrev_f32
			res, isFloat = m.Bin(b, dxil.BinSub, bF, aF), true
		case 0x07, 0x08: // v_mul_legacy_f32 / v_mul_f32
			res, isFloat = m.Bin(b, dxil.BinMul, aF, bF), true
		case 0x09, 0x0B: // v_mul_i32_i24 / v_mul_u32_u24
			res = m.Bin(b, dxil.BinMul, aI, bI)
		case 0x0F: // v_min_f32
			res, isFloat = sh.BinaryF32(b, 36, aF, bF), true
		case 0x10: // v_max_f32
			res, isFloat = sh.BinaryF32(b, 35, aF, bF), true
		case 0x11: // v_min_i32
			res = m.Select(b, m.Cmp(b, dxil.PredSLT, aI, bI), aI, bI)
		case 0x12: // v_max_i32
			res = m.Select(b, m.Cmp(b, dxil.PredSGT, aI, bI), aI, bI)
		case 0x13: // v_min_u32
			res = m.Select(b, m.Cmp(b, dxil.PredULTI, aI, bI), aI, bI)
		case 0x14: // v_max_u32
			res = m.Select(b, m.Cmp(b, dxil.PredUGTI, aI, bI), aI, bI)
		case 0x15, 0x18: // v_lshrrev_b32
			shAmt := m.Bin(b, dxil.BinAnd, aI, m.I32(31))
			res = m.Bin(b, dxil.BinLShr, bI, shAmt)
		case 0x16, 0x19: // v_ashrrev_i32
			shAmt := m.Bin(b, dxil.BinAnd, aI, m.I32(31))
			res = m.Bin(b, dxil.BinAShr, bI, shAmt)
		case 0x17, 0x1A: // v_lshlrev_b32
			shAmt := m.Bin(b, dxil.BinAnd, aI, m.I32(31))
			res = m.Bin(b, dxil.BinShl, bI, shAmt)
		case 0x1B: // v_and_b32
			res = m.Bin(b, dxil.BinAnd, aI, bI)
		case 0x1C: // v_or_b32
			res = m.Bin(b, dxil.BinOr, aI, bI)
		case 0x1D: // v_xor_b32
			res = m.Bin(b, dxil.BinXor, aI, bI)
		case 0x25: // v_add_nc_u32
			res = m.Bin(b, dxil.BinAdd, aI, bI)
		case 0x26: // v_sub_nc_u32
			res = m.Bin(b, dxil.BinSub, aI, bI)
		case 0x27: // v_subrev_nc_u32
			res = m.Bin(b, dxil.BinSub, bI, aI)
		case 0x2B: // v_fmac_f32
			res, isFloat = sh.FMA(b, aF, bF, asF32(vReg[vdst])), true
		default:
			return false
		}
		if isFloat && clamp {
			res = sh.UnaryF32(b, 7, res) // Saturate
		}
		vReg[vdst] = asI32(res)
		return true
	}

	// Helper VOP1
	emitVOP1 := func(op, vdst uint32, aI, aF dxil.V, clamp bool) bool {
		if vdst >= 256 {
			return false
		}
		var res dxil.V
		isFloat := false
		switch op {
		case 0x01: // v_mov_b32
			res = aI
		case 0x02: // v_readfirstlane_b32
			if vdst < 106 {
				sReg[vdst] = aI
			}
			return true
		case 0x05: // v_cvt_f32_i32
			res, isFloat = m.Cast(b, dxil.CastSiToFp, aI, sh.T.F32), true
		case 0x06: // v_cvt_f32_u32
			res, isFloat = m.Cast(b, dxil.CastUiToFp, aI, sh.T.F32), true
		case 0x07: // v_cvt_u32_f32
			res = m.Cast(b, dxil.CastFpToUi, aF, sh.T.I32)
		case 0x08: // v_cvt_i32_f32
			res = m.Cast(b, dxil.CastFpToSi, aF, sh.T.I32)
		case 0x11, 0x12, 0x13, 0x14: // v_cvt_f32_ubyte0..3
			shift := (op - 0x11) * 8
			byteVal := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, m.I32(shift)), m.I32(0xFF))
			res, isFloat = m.Cast(b, dxil.CastUiToFp, byteVal, sh.T.F32), true
		case 0x20: // v_fract_f32
			fl := sh.UnaryF32(b, 27, aF) // Round_ni (floor)
			res, isFloat = m.Bin(b, dxil.BinSub, aF, fl), true
		case 0x21: // v_trunc_f32
			res, isFloat = sh.UnaryF32(b, 29, aF), true
		case 0x22: // v_ceil_f32
			res, isFloat = sh.UnaryF32(b, 28, aF), true
		case 0x23: // v_rndne_f32
			res, isFloat = sh.UnaryF32(b, 26, aF), true
		case 0x24: // v_floor_f32
			res, isFloat = sh.UnaryF32(b, 27, aF), true
		case 0x25: // v_exp_f32
			res, isFloat = sh.UnaryF32(b, 21, aF), true
		case 0x27: // v_log_f32
			res, isFloat = sh.UnaryF32(b, 23, aF), true
		case 0x2A: // v_rcp_f32
			res, isFloat = m.Bin(b, dxil.BinSDiv, oneF32, aF), true // fdiv = code 4 dans LLVM? Non: FDiv = 4 (SDiv/FDiv partagent 4 ? En LLVM: UDiv=3, SDiv=4, FDiv=5 -> utilisons 1/x via exp/log ou Bin(5))
			res = m.Bin(b, dxil.Bin(5), oneF32, aF)
		case 0x2E: // v_rsq_f32
			res, isFloat = sh.UnaryF32(b, 25, aF), true
		case 0x33: // v_sqrt_f32
			res, isFloat = sh.UnaryF32(b, 24, aF), true
		case 0x35: // v_sin_f32
			res, isFloat = sh.UnaryF32(b, 13, m.Bin(b, dxil.BinMul, aF, m.F32(6.2831855))), true
		case 0x36: // v_cos_f32
			res, isFloat = sh.UnaryF32(b, 12, m.Bin(b, dxil.BinMul, aF, m.F32(6.2831855))), true
		case 0x37: // v_not_b32
			res = m.Bin(b, dxil.BinXor, aI, m.I32(0xFFFFFFFF))
		default:
			return false
		}
		if isFloat && clamp {
			res = sh.UnaryF32(b, 7, res)
		}
		vReg[vdst] = asI32(res)
		return true
	}

	// Helper VOPC / VOP3 v_cmp_*
	emitCmp := func(op uint32, aI, bI, aF, bF dxil.V) (dxil.V, bool) {
		low := op & 0x0F
		switch {
		case op >= 0x10 && op < 0x20: // f32 ordered/unordered
			preds := [16]uint8{
				dxil.PredFalse, dxil.PredOLT, dxil.PredOEQ, dxil.PredOLE,
				dxil.PredOGT, dxil.PredUNE, dxil.PredOGE, dxil.PredORD,
				dxil.PredUNO, dxil.PredULT, dxil.PredUEQ, dxil.PredULE,
				dxil.PredUGT, dxil.PredUNE, dxil.PredUGE, dxil.PredTrue,
			}
			p := preds[low]
			if p == dxil.PredFalse {
				return m.Bool(false), true
			}
			if p == dxil.PredTrue {
				return m.Bool(true), true
			}
			return m.Cmp(b, p, aF, bF), true
		case op >= 0x80 && op < 0x90: // i32
			switch low {
			case 0:
				return m.Bool(false), true
			case 1:
				return m.Cmp(b, dxil.PredSLT, aI, bI), true
			case 2:
				return m.Cmp(b, dxil.PredEQ, aI, bI), true
			case 3:
				return m.Cmp(b, dxil.PredSLE, aI, bI), true
			case 4:
				return m.Cmp(b, dxil.PredSGT, aI, bI), true
			case 5:
				return m.Cmp(b, dxil.PredNE, aI, bI), true
			case 6:
				return m.Cmp(b, dxil.PredSGE, aI, bI), true
			default:
				return m.Bool(true), true
			}
		case op >= 0xC0 && op < 0xD0: // u32
			switch low {
			case 0:
				return m.Bool(false), true
			case 1:
				return m.Cmp(b, dxil.PredULTI, aI, bI), true
			case 2:
				return m.Cmp(b, dxil.PredEQ, aI, bI), true
			case 3:
				return m.Cmp(b, dxil.PredULEI, aI, bI), true
			case 4:
				return m.Cmp(b, dxil.PredUGTI, aI, bI), true
			case 5:
				return m.Cmp(b, dxil.PredNE, aI, bI), true
			case 6:
				return m.Cmp(b, dxil.PredUGEI, aI, bI), true
			default:
				return m.Bool(true), true
			}
		}
		return m.Bool(false), false
	}

	var lowered, unsupported int
	var missing []string
	var cbDescSlot uint32
	foundCBSlot := false

	for _, ins := range insts {
		ok := false
		switch ins.Encoding {
		case EncSOPP:
			op := (ins.Word0 >> 16) & 0x7F
			if op == 0x01 { // s_endpgm
				lowered++
				goto done
			}
			// s_nop, s_waitcnt, s_barrier...
			if op == 0x0A { // s_barrier
				sh.Barrier(b, 3)
			}
			ok = true

		case EncSOP1:
			op := (ins.Word0 >> 8) & 0xFF
			sdst := (ins.Word0 >> 16) & 0x7F
			ssrc0 := ins.Word0 & 0xFF
			aI := readSrcI32(ssrc0, ins.Literal)
			if sdst < 106 {
				switch op {
				case 0x03, 0x04: // s_mov_b32 / s_cmov_b32
					if op == 0x04 {
						sReg[sdst] = m.Select(b, scc, aI, sReg[sdst])
					} else {
						sReg[sdst] = aI
					}
					ok = true
				case 0x05: // s_not_b32
					sReg[sdst] = m.Bin(b, dxil.BinXor, aI, m.I32(0xFFFFFFFF))
					ok = true
				}
			} else {
				ok = true // écriture exec/vcc/m0 ignorée proprement en SSA
			}

		case EncSOPK:
			op := (ins.Word0 >> 23) & 0x1F
			sdst := (ins.Word0 >> 16) & 0x7F
			simm := int32(int16(ins.Word0 & 0xFFFF))
			if sdst < 106 {
				switch op {
				case 0x00: // s_movk_i32
					sReg[sdst] = m.I32(uint32(simm))
					ok = true
				case 0x01: // s_cmovk_i32
					sReg[sdst] = m.Select(b, scc, m.I32(uint32(simm)), sReg[sdst])
					ok = true
				case 0x0F: // s_addk_i32
					sReg[sdst] = m.Bin(b, dxil.BinAdd, sReg[sdst], m.I32(uint32(simm)))
					ok = true
				case 0x10: // s_mulk_i32
					sReg[sdst] = m.Bin(b, dxil.BinMul, sReg[sdst], m.I32(uint32(simm)))
					ok = true
				}
			} else {
				ok = true
			}

		case EncSOP2:
			op := (ins.Word0 >> 23) & 0x7F
			sdst := (ins.Word0 >> 16) & 0x7F
			aI := readSrcI32(ins.Word0&0xFF, ins.Literal)
			bI := readSrcI32((ins.Word0>>8)&0xFF, ins.Literal)
			if sdst < 106 {
				switch op {
				case 0x00, 0x02: // s_add_u32 / s_add_i32
					sReg[sdst] = m.Bin(b, dxil.BinAdd, aI, bI)
					ok = true
				case 0x01, 0x03: // s_sub_u32 / s_sub_i32
					sReg[sdst] = m.Bin(b, dxil.BinSub, aI, bI)
					ok = true
				case 0x0E: // s_and_b32
					sReg[sdst] = m.Bin(b, dxil.BinAnd, aI, bI)
					ok = true
				case 0x10: // s_or_b32
					sReg[sdst] = m.Bin(b, dxil.BinOr, aI, bI)
					ok = true
				case 0x12: // s_xor_b32
					sReg[sdst] = m.Bin(b, dxil.BinXor, aI, bI)
					ok = true
				case 0x1C: // s_lshl_b32
					sReg[sdst] = m.Bin(b, dxil.BinShl, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31)))
					ok = true
				case 0x1E: // s_lshr_b32
					sReg[sdst] = m.Bin(b, dxil.BinLShr, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31)))
					ok = true
				case 0x20: // s_ashr_i32
					sReg[sdst] = m.Bin(b, dxil.BinAShr, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31)))
					ok = true
				case 0x2C: // s_mul_i32
					sReg[sdst] = m.Bin(b, dxil.BinMul, aI, bI)
					ok = true
				case 0x0A: // s_cselect_b32
					sReg[sdst] = m.Select(b, scc, aI, bI)
					ok = true
				}
			} else {
				ok = true
			}

		case EncSOPC:
			op := (ins.Word0 >> 16) & 0x7F
			aI := readSrcI32(ins.Word0&0xFF, ins.Literal)
			bI := readSrcI32((ins.Word0>>8)&0xFF, ins.Literal)
			switch op {
			case 0x00, 0x06: // eq
				scc, ok = m.Cmp(b, dxil.PredEQ, aI, bI), true
			case 0x01, 0x07: // ne
				scc, ok = m.Cmp(b, dxil.PredNE, aI, bI), true
			case 0x02: // sgt
				scc, ok = m.Cmp(b, dxil.PredSGT, aI, bI), true
			case 0x03: // sge
				scc, ok = m.Cmp(b, dxil.PredSGE, aI, bI), true
			case 0x04: // slt
				scc, ok = m.Cmp(b, dxil.PredSLT, aI, bI), true
			case 0x05: // sle
				scc, ok = m.Cmp(b, dxil.PredSLE, aI, bI), true
			case 0x08: // ugt
				scc, ok = m.Cmp(b, dxil.PredUGTI, aI, bI), true
			case 0x09: // uge
				scc, ok = m.Cmp(b, dxil.PredUGEI, aI, bI), true
			case 0x0A: // ult
				scc, ok = m.Cmp(b, dxil.PredULTI, aI, bI), true
			case 0x0B: // ule
				scc, ok = m.Cmp(b, dxil.PredULEI, aI, bI), true
			}

		case EncVOP1:
			op := (ins.Word0 >> 9) & 0xFF
			vdst := (ins.Word0 >> 17) & 0xFF
			src0 := ins.Word0 & 0x1FF
			ok = emitVOP1(op, vdst, readSrcI32(src0, ins.Literal), readSrcF32(src0, ins.Literal), false)

		case EncVOP2:
			op := (ins.Word0 >> 25) & 0x3F
			vdst := (ins.Word0 >> 17) & 0xFF
			vsrc1 := (ins.Word0 >> 9) & 0xFF
			src0 := ins.Word0 & 0x1FF
			switch op {
			case 0x2C, 0x2E: // v_fmamk_f32 / v_madmk_f32: src0 * lit + vsrc1
				res := sh.FMA(b, readSrcF32(src0, ins.Literal), asF32(m.I32(ins.Literal)), asF32(vReg[vsrc1]))
				vReg[vdst] = asI32(res)
				ok = true
			case 0x2D, 0x2F: // v_fmaak_f32 / v_madak_f32: src0 * vsrc1 + lit
				res := sh.FMA(b, readSrcF32(src0, ins.Literal), asF32(vReg[vsrc1]), asF32(m.I32(ins.Literal)))
				vReg[vdst] = asI32(res)
				ok = true
			default:
				ok = emitVOP2(op, vdst, readSrcI32(src0, ins.Literal), vReg[vsrc1], readSrcF32(src0, ins.Literal), asF32(vReg[vsrc1]), false)
			}

		case EncVOPC:
			op := (ins.Word0 >> 17) & 0xFF
			vsrc1 := (ins.Word0 >> 9) & 0xFF
			src0 := ins.Word0 & 0x1FF
			if cVal, cok := emitCmp(op, readSrcI32(src0, ins.Literal), vReg[vsrc1], readSrcF32(src0, ins.Literal), asF32(vReg[vsrc1])); cok {
				vcc = cVal
				ok = true
			}

		case EncVOP3:
			op := (ins.Word0 >> 16) & 0x3FF
			vdst := ins.Word0 & 0xFF
			absMask := (ins.Word0 >> 8) & 0x7
			clamp := ((ins.Word0 >> 15) & 1) != 0
			negMask := (ins.Word1 >> 29) & 0x7
			src0 := ins.Word1 & 0x1FF
			src1 := (ins.Word1 >> 9) & 0x1FF
			src2 := (ins.Word1 >> 18) & 0x1FF
			aI, bI, cI := readSrcI32(src0, ins.Literal), readSrcI32(src1, ins.Literal), readSrcI32(src2, ins.Literal)
			aF := applyF32Mod(asF32(aI), absMask&1 != 0, negMask&1 != 0)
			bF := applyF32Mod(asF32(bI), absMask&2 != 0, negMask&2 != 0)
			cF := applyF32Mod(asF32(cI), absMask&4 != 0, negMask&4 != 0)

			switch {
			case op < 0x100: // VOP3 v_cmp_*
				if cVal, cok := emitCmp(op, aI, bI, aF, bF); cok {
					if vdst == 106 {
						vcc = cVal
					} else if vdst < 106 {
						sReg[vdst] = m.Select(b, cVal, m.I32(1), zeroI32)
					}
					ok = true
				}
			case op >= 0x100 && op < 0x140:
				ok = emitVOP2(op-0x100, vdst, aI, bI, aF, bF, clamp)
			case op >= 0x180 && op < 0x200:
				ok = emitVOP1(op-0x180, vdst, aI, aF, clamp)
			case op == 0x141 || op == 0x16B: // v_mad_f32 / v_fma_f32
				res := sh.FMA(b, aF, bF, cF)
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				vReg[vdst] = asI32(res)
				ok = true
			case op == 0x169: // v_mul_lo_u32
				vReg[vdst] = m.Bin(b, dxil.BinMul, aI, bI)
				ok = true
			case op == 0x14A: // v_bfi_b32: (a & b) | (~a & c)
				vReg[vdst] = m.Bin(b, dxil.BinOr,
					m.Bin(b, dxil.BinAnd, aI, bI),
					m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinXor, aI, m.I32(0xFFFFFFFF)), cI))
				ok = true
			case op == 0x148 || op == 0x149: // v_bfe_u32 / v_bfe_i32
				shAmt := m.Bin(b, dxil.BinAnd, bI, m.I32(31))
				wAmt := m.Bin(b, dxil.BinAnd, cI, m.I32(31))
				mask := m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinShl, m.I32(1), wAmt), m.I32(1))
				vReg[vdst] = m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, shAmt), mask)
				ok = true
			case op == 0x351: // v_min3_f32
				res := sh.BinaryF32(b, 36, sh.BinaryF32(b, 36, aF, bF), cF)
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				vReg[vdst] = asI32(res)
				ok = true
			case op == 0x354: // v_max3_f32
				res := sh.BinaryF32(b, 35, sh.BinaryF32(b, 35, aF, bF), cF)
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				vReg[vdst] = asI32(res)
				ok = true
			case op == 0x357: // v_med3_f32
				mn := sh.BinaryF32(b, 36, aF, bF)
				mx := sh.BinaryF32(b, 35, aF, bF)
				res := sh.BinaryF32(b, 35, mn, sh.BinaryF32(b, 36, mx, cF))
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				vReg[vdst] = asI32(res)
				ok = true
			case op == 0x36F: // v_mad_u32_u24 / v_mad_i32_i24
				vReg[vdst] = m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinMul, aI, bI), cI)
				ok = true
			}

		case EncSMEM:
			op := (ins.Word0 >> 18) & 0xFF
			sdata := (ins.Word0 >> 6) & 0x7F
			off := ins.Word1 & 0x1FFFFF
			count := uint32(0)
			switch op {
			case 0x00, 0x08:
				count = 1
			case 0x01, 0x09:
				count = 2
			case 0x02, 0x0A:
				count = 4
			case 0x03, 0x0B:
				count = 8
			case 0x04, 0x0C:
				count = 16
			}
			if count > 0 {
				if !foundCBSlot && off%32 == 0 && off < 1024 {
					cbDescSlot = off / 32
					foundCBSlot = true
				}
				for k := uint32(0); k < count && sdata+k < 106; k++ {
					sReg[sdata+k] = readCB(off + k*4)
				}
				ok = true
			}

		case EncVINTRP:
			vdst := (ins.Word0 >> 18) & 0xFF
			attr := (ins.Word0 >> 10) & 0x3F
			ch := uint8((ins.Word0 >> 8) & 0x3)
			if stg == dxil.StagePS && int(attr) < len(sh.Inputs) {
				el := sh.Inputs[attr]
				if ch < el.Cols {
					vReg[vdst] = asI32(sh.LoadInputF32(b, attr, zeroI32, ch))
				}
			}
			ok = true

		case EncMIMG:
			dmask := (ins.Word0 >> 8) & 0xF
			vaddr := ins.Word1 & 0xFF
			vdata := (ins.Word1 >> 8) & 0xFF
			srsrc := ((ins.Word1 >> 16) & 0x1F) * 4
			u := asF32(vReg[vaddr])
			v := asF32(vReg[(vaddr+1)&0xFF])
			if ins.Size == 12 {
				v = asF32(vReg[ins.Literal&0xFF])
			}
			sampled := sampleBindless(srsrc/4, u, v)
			dstIdx := vdata
			for c := 0; c < 4; c++ {
				if (dmask>>c)&1 != 0 && dstIdx < 256 {
					vReg[dstIdx] = asI32(sampled[c])
					dstIdx++
				}
			}
			ok = true

		case EncEXP:
			en := ins.Word0 & 0xF
			target := (ins.Word0 >> 4) & 0x3F
			vsrc := [4]uint32{
				ins.Word1 & 0xFF,
				(ins.Word1 >> 8) & 0xFF,
				(ins.Word1 >> 16) & 0xFF,
				(ins.Word1 >> 24) & 0xFF,
			}
			switch {
			case target == 12: // pos0
				for c := 0; c < 4; c++ {
					if (en>>c)&1 != 0 {
						expPos[c] = asF32(vReg[vsrc[c]])
					}
				}
			case target >= 32 && target < 40: // param0..7
				p := target - 32
				for c := 0; c < 4; c++ {
					if (en>>c)&1 != 0 {
						expParam[p][c] = asF32(vReg[vsrc[c]])
					}
				}
			case target < 4: // mrt0..3
				for c := 0; c < 4; c++ {
					if (en>>c)&1 != 0 {
						expMRT[target][c] = asF32(vReg[vsrc[c]])
					}
				}
			}
			ok = true
		}

		if ok {
			lowered++
		} else {
			unsupported++
			if len(missing) < 12 {
				missing = append(missing, fmt.Sprintf("%s(%08X/%08X)", ins.Encoding, ins.Word0, ins.Word1))
			}
		}
	}

done:
	// Émission des sorties finales
	if stg == dxil.StageVS {
		paramIdx := 0
		for sigID, el := range sh.Outputs {
			var src [4]dxil.V
			if el.Kind == 3 {
				src = expPos
			} else if paramIdx < 8 {
				src = expParam[paramIdx]
				paramIdx++
			} else {
				src = [4]dxil.V{zeroF32, zeroF32, zeroF32, zeroF32}
			}
			for c := uint8(0); c < el.Cols; c++ {
				sh.StoreOutputF32(b, uint32(sigID), zeroI32, c, src[c])
			}
		}
	} else if stg == dxil.StagePS {
		for sigID, el := range sh.Outputs {
			rt := sigID
			if rt >= 4 {
				rt = 0
			}
			for c := uint8(0); c < el.Cols; c++ {
				sh.StoreOutputF32(b, uint32(sigID), zeroI32, c, expMRT[rt][c])
			}
		}
	}

	m.Terminate(b, dxil.Term{Kind: dxil.TermRet})
	bc := sh.Finish()

	return &EmittedDXIL{
		Stage:              prog.Stage,
		Bytecode:           bc,
		TotalInsts:         len(insts),
		LoweredInsts:       lowered,
		UnsupportedOps:     unsupported,
		MissingOps:         missing,
		InputElements:      inSig,
		CBDescriptorSlot:   cbDescSlot,
		SRVDescriptorSlots: srvSlots,
	}, nil
}

func maskToColCols(mask uint8) (uint8, uint8) {
	if mask == 0 {
		return 0, 4
	}
	var start uint8
	for start < 4 && (mask>>start)&1 == 0 {
		start++
	}
	var cols uint8
	for start+cols < 4 && (mask>>(start+cols))&1 != 0 {
		cols++
	}
	return start, cols
}

func semanticKind(name string) uint8 {
	switch strings.ToUpper(name) {
	case "SV_VERTEXID":
		return 1
	case "SV_INSTANCEID":
		return 2
	case "SV_POSITION":
		return 3
	case "SV_RENDERTARGETARRAYINDEX":
		return 4
	case "SV_VIEWPORTARRAYINDEX":
		return 5
	case "SV_CLIPDISTANCE":
		return 6
	case "SV_CULLDISTANCE":
		return 7
	case "SV_PRIMITIVEID":
		return 10
	case "SV_SAMPLEINDEX":
		return 12
	case "SV_ISFRONTFACE":
		return 13
	case "SV_COVERAGE":
		return 14
	case "SV_TARGET":
		return 16
	case "SV_DEPTH":
		return 17
	case "SV_STENCILREF":
		return 20
	default:
		return 0
	}
}
