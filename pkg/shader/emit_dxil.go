package shader

import (
	"encoding/binary"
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
// Architecture inspirée de VIctory (DXIL pur, SSA, DCE) et Leonida (masquage EXEC par lane,
// MUBUF/MTBUF/DS/MIMG, WaveReadLaneFirst) :
//   - 106 SGPRs + 256 VGPRs en SSA pur (0 tableau mémoire, 0 spill VRAM)
//   - ~1-5 ms par shader même sur les gros shaders 3D de 2 500+ instructions
//   - Liaison hybride t0..t3 + s0 (UI/artworks/textures) et ResourceDescriptorHeap[] (SM 6.6 Bindless)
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
	case StageMS, StageGS:
		stg = dxil.StageMS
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

	toDXILSig := func(els []SigElement, isOutput bool) []dxil.SigElement {
		out := make([]dxil.SigElement, 0, len(els))
		for _, el := range els {
			col, cols := maskToColCols(el.Mask)
			if cols == 0 {
				cols = 4
			}
			kind := semanticKind(el.SemanticName)
			comp := uint8(9) // f32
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
		// Si le VS 3D n'a pas d'InputLayout classique (fetch manuel via MUBUF/MTBUF ou triangle procédural),
		// déclarer automatiquement SV_VertexID (v0) et SV_InstanceID (v1) comme sur RDNA2 matériel.
		if len(sh.Inputs) == 0 {
			sh.Inputs = []dxil.SigElement{
				{Name: "SV_VertexID", Index: 0, Kind: 1, Comp: 5, Interp: 0, HasRow: true, Row: 0, Col: 0, Cols: 1, Usage: 0x1},
				{Name: "SV_InstanceID", Index: 0, Kind: 2, Comp: 5, Interp: 0, HasRow: true, Row: 1, Col: 0, Cols: 1, Usage: 0x1},
			}
		}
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
			rawOuts := toDXILSig(outSig, true)
			filtered := make([]dxil.SigElement, 0, len(rawOuts))
			for _, el := range rawOuts {
				if el.Kind == 16 && el.Row < 4 {
					filtered = append(filtered, el)
				}
			}
			sh.Outputs = filtered
		}
		if len(sh.Outputs) == 0 {
			sh.Outputs = []dxil.SigElement{
				{Name: "SV_Target", Index: 0, Kind: 16, Comp: 9, Interp: 0, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
			}
		}
	} else if stg == dxil.StageCS {
		if prog.ThreadGroup[0] > 0 && prog.ThreadGroup[1] > 0 && prog.ThreadGroup[2] > 0 &&
			prog.ThreadGroup[0]*prog.ThreadGroup[1]*prog.ThreadGroup[2] <= 1024 {
			sh.Threads = prog.ThreadGroup
		} else {
			sh.Threads = [3]uint32{64, 1, 1}
		}
	} else if stg == dxil.StageMS {
		sh.Threads = [3]uint32{128, 1, 1}
		sh.Mesh = &dxil.MeshInfo{
			MaxVertices:   128,
			MaxPrimitives: 128,
			Topology:      2, // triangle
		}
		if len(outSig) > 0 {
			sh.Outputs = toDXILSig(outSig, true)
		} else {
			sh.Outputs = []dxil.SigElement{
				{Name: "SV_Position", Index: 0, Kind: 3, Comp: 9, Interp: 4, HasRow: true, Row: 0, Col: 0, Cols: 4, Usage: 0xF},
			}
		}
	}

	// Fichier de registres SSA pur (106 SGPRs + 256 VGPRs, 0 tableau mémoire)
	zeroI32 := m.I32(0)
	oneI32 := m.I32(1)
	allOnes := m.I32(0xFFFFFFFF)
	zeroF32 := m.F32(0)
	oneF32 := m.F32(1)
	trueB := m.Bool(true)
	falseB := m.Bool(false)

	sReg := make([]dxil.V, 106)
	vReg := make([]dxil.V, 256)
	for i := range sReg {
		sReg[i] = zeroI32
	}
	for i := range vReg {
		vReg[i] = zeroI32
	}
	scc := falseB
	vcc := falseB
	execMask := trueB
	execStaticTrue := true

	writeV := func(vdst uint32, val dxil.V) {
		if vdst >= 256 {
			return
		}
		if execStaticTrue {
			vReg[vdst] = val
		} else {
			vReg[vdst] = m.Select(b, execMask, val, vReg[vdst])
		}
	}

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
	boolToI32 := func(v dxil.V) dxil.V { return m.Select(b, v, allOnes, zeroI32) }
	i32ToBool := func(v dxil.V) dxil.V { return m.Cmp(b, dxil.PredNE, v, zeroI32) }

	// CBV racine paresseux (b0 pour VS/CS, b1 pour PS) — toujours émis dans sh.Entry pour dominer tout le CFG.
	cbSlot := uint32(0)
	if stg == dxil.StagePS {
		cbSlot = 1
	}
	var cbHandle dxil.V
	hasCB := false
	getCB := func() dxil.V {
		if !hasCB {
			cbHandle = sh.DeclareRootCBV(sh.Entry, cbSlot, dxil.UserDataSpace)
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
	readCBDynamic := func(byteOffV dxil.V) dxil.V {
		regIdx := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, byteOffV, m.I32(4)), m.I32(4095))
		comp := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, byteOffV, m.I32(2)), m.I32(3))
		v4 := sh.CBufferLoadF32(b, getCB(), regIdx)
		r01 := m.Select(b, m.Cmp(b, dxil.PredEQ, comp, zeroI32), asI32(v4[0]), asI32(v4[1]))
		r23 := m.Select(b, m.Cmp(b, dxil.PredEQ, comp, m.I32(2)), asI32(v4[2]), asI32(v4[3]))
		return m.Select(b, m.Cmp(b, dxil.PredULTI, comp, m.I32(2)), r01, r23)
	}

	// Table de Pages GPU 2 niveaux paresseuse (t0, space 2) : traduit une adresse virtuelle 64-bit
	// invitée (vaLo, vaHi) en lecture ByteAddressBuffer dans ResourceDescriptorHeap[view] sans branche.
	var ptHandle dxil.V
	hasPT := false
	getPageTable := func() dxil.V {
		if !hasPT {
			ptHandle = sh.DeclareRootRawSRV(sh.Entry, 0, dxil.MemorySpace)
			hasPT = true
		}
		return ptHandle
	}
	addVA := func(lo, hi, delta dxil.V) (dxil.V, dxil.V) {
		newLo := m.Bin(b, dxil.BinAdd, lo, delta)
		carry := m.Select(b, m.Cmp(b, dxil.PredULTI, newLo, lo), oneI32, zeroI32)
		newHi := m.Bin(b, dxil.BinAdd, hi, carry)
		return newLo, newHi
	}
	loadFromGuestVA := func(vaLo, vaHi dxil.V, count uint32) ([]dxil.V, dxil.V) {
		pt := getPageTable()
		l1Idx := m.Bin(b, dxil.BinOr,
			m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, vaHi, m.I32(0xFF)), m.I32(4)),
			m.Bin(b, dxil.BinLShr, vaLo, m.I32(28)))
		blk := sh.RawBufferLoadI32(b, pt, m.Bin(b, dxil.BinShl, l1Idx, m.I32(2)), 1)[0]
		l2Idx := m.Bin(b, dxil.BinOr,
			m.Bin(b, dxil.BinShl, blk, m.I32(12)),
			m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, vaLo, m.I32(16)), m.I32(0xFFF)))
		l2Off := m.Bin(b, dxil.BinAdd, m.I32(16384), m.Bin(b, dxil.BinShl, l2Idx, m.I32(3)))
		entry := sh.RawBufferLoadI32(b, pt, l2Off, 3)
		bufOff := m.Bin(b, dxil.BinSub, vaLo, entry[1])
		isMapped := m.Bin(b, dxil.BinAnd,
			m.Cmp(b, dxil.PredUGEI, entry[0], m.I32(930000)),
			m.Cmp(b, dxil.PredULTI, entry[0], m.I32(949968)))
		var bufH dxil.V
		if stg == dxil.StageCS {
			// En Compute (StageCS), PagePoolBuf est en D3D12_RESOURCE_STATE_UNORDERED_ACCESS :
			// lire via la vue UAV jumelle (+20000) garantit 0 conflit d'état D3D12 et cohérence totale avec les écritures !
			uavSlot := m.Select(b, isMapped, m.Bin(b, dxil.BinAdd, entry[0], m.I32(20000)), m.I32(990000))
			bufH = sh.CreateHandleFromHeap(b, uavSlot, false, true, 11|0x1000, 0)
		} else {
			bufH = sh.CreateHandleFromHeap(b, entry[0], false, true, 11, 0)
		}
		res := make([]dxil.V, count)
		for k := uint32(0); k < count; k += 4 {
			rem := count - k
			if rem > 4 {
				rem = 4
			}
			mask := uint8((1 << rem) - 1)
			offK := bufOff
			if k > 0 {
				offK = m.Bin(b, dxil.BinAdd, bufOff, m.I32(k*4))
			}
			loaded := sh.RawBufferLoadI32(b, bufH, offK, mask)
			for j := uint32(0); j < rem; j++ {
				res[k+j] = loaded[j]
			}
		}
		return res, isMapped
	}
	// storeToGuestVA écrit jusqu'à 4 dwords dans le PagePoolBuf VRAM DEFAULT via le slot UAV jumelé (+20000)
	// de la Table de Pages GPU 2 niveaux (t0, space 2) : persistance réelle Compute UAV -> Mesh/Pixel SRV !
	storeToGuestVA := func(vaLo, vaHi, v0, v1, v2, v3 dxil.V, mask uint8) {
		// PagePoolBuf n'est en état D3D12_RESOURCE_STATE_UNORDERED_ACCESS que pendant les passes Compute (StageCS).
		if stg != dxil.StageCS {
			return
		}
		pt := getPageTable()
		l1Idx := m.Bin(b, dxil.BinOr,
			m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, vaHi, m.I32(0xFF)), m.I32(4)),
			m.Bin(b, dxil.BinLShr, vaLo, m.I32(28)))
		blk := sh.RawBufferLoadI32(b, pt, m.Bin(b, dxil.BinShl, l1Idx, m.I32(2)), 1)[0]
		l2Idx := m.Bin(b, dxil.BinOr,
			m.Bin(b, dxil.BinShl, blk, m.I32(12)),
			m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, vaLo, m.I32(16)), m.I32(0xFFF)))
		l2Off := m.Bin(b, dxil.BinAdd, m.I32(16384), m.Bin(b, dxil.BinShl, l2Idx, m.I32(3)))
		entry := sh.RawBufferLoadI32(b, pt, l2Off, 3)
		bufOff := m.Bin(b, dxil.BinSub, vaLo, entry[1])
		// srvSlot ∈ [930000, 946384) -> uavSlot = srvSlot + 20000 (950000..966383), sinon DefaultNullUAVSlot (990000)
		inRange := m.Bin(b, dxil.BinAnd,
			m.Cmp(b, dxil.PredUGEI, entry[0], m.I32(930000)),
			m.Cmp(b, dxil.PredULTI, entry[0], m.I32(949968)))
		uavSlot := m.Select(b, inRange, m.Bin(b, dxil.BinAdd, entry[0], m.I32(20000)), m.I32(990000))
		bufH := sh.CreateHandleFromHeap(b, uavSlot, false, true, 11|0x1000, 0)
		sh.RawBufferStoreI32(b, bufH, bufOff, v0, v1, v2, v3, mask)
	}
	// Opération atomique 32-bit matérielle sur adresse virtuelle 64-bit dans PagePoolBuf VRAM DEFAULT
	// (indispensable pour InterlockedAdd des compteurs ExecuteIndirect(DISPATCH_MESH) du GPU culling !).
	atomicGuestVA := func(vaLo, vaHi, val, cmpVal dxil.V, gfxOp uint32) dxil.V {
		if stg != dxil.StageCS {
			return zeroI32
		}
		pt := getPageTable()
		l1Idx := m.Bin(b, dxil.BinOr,
			m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, vaHi, m.I32(0xFF)), m.I32(4)),
			m.Bin(b, dxil.BinLShr, vaLo, m.I32(28)))
		blk := sh.RawBufferLoadI32(b, pt, m.Bin(b, dxil.BinShl, l1Idx, m.I32(2)), 1)[0]
		l2Idx := m.Bin(b, dxil.BinOr,
			m.Bin(b, dxil.BinShl, blk, m.I32(12)),
			m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, vaLo, m.I32(16)), m.I32(0xFFF)))
		l2Off := m.Bin(b, dxil.BinAdd, m.I32(16384), m.Bin(b, dxil.BinShl, l2Idx, m.I32(3)))
		entry := sh.RawBufferLoadI32(b, pt, l2Off, 3)
		bufOff := m.Bin(b, dxil.BinSub, vaLo, entry[1])
		inRange := m.Bin(b, dxil.BinAnd,
			m.Cmp(b, dxil.PredUGEI, entry[0], m.I32(930000)),
			m.Cmp(b, dxil.PredULTI, entry[0], m.I32(949968)))
		uavSlot := m.Select(b, inRange, m.Bin(b, dxil.BinAdd, entry[0], m.I32(20000)), m.I32(990000))
		bufH := sh.CreateHandleFromHeap(b, uavSlot, false, true, 11|0x1000, 0)
		switch gfxOp {
		case 0x31: // cmpswap
			return sh.AtomicCompareExchangeI32(b, bufH, bufOff, cmpVal, val)
		case 0x30: // swap
			return sh.AtomicBinOpI32(b, bufH, 8, bufOff, val)
		case 0x33: // sub
			return sh.AtomicBinOpI32(b, bufH, 0, bufOff, m.Bin(b, dxil.BinSub, zeroI32, val))
		case 0x35: // smin
			return sh.AtomicBinOpI32(b, bufH, 4, bufOff, val)
		case 0x36: // umin
			return sh.AtomicBinOpI32(b, bufH, 6, bufOff, val)
		case 0x37: // smax
			return sh.AtomicBinOpI32(b, bufH, 5, bufOff, val)
		case 0x38: // umax
			return sh.AtomicBinOpI32(b, bufH, 7, bufOff, val)
		case 0x39: // and
			return sh.AtomicBinOpI32(b, bufH, 1, bufOff, val)
		case 0x3A: // or
			return sh.AtomicBinOpI32(b, bufH, 2, bufOff, val)
		case 0x3B: // xor
			return sh.AtomicBinOpI32(b, bufH, 3, bufOff, val)
		default: // 0x32: add
			return sh.AtomicBinOpI32(b, bufH, 0, bufOff, val)
		}
	}

	// Lecture de l'adresse virtuelle 64-bit d'un Buffer UAV1 Bindless depuis la table latérale (slot SRV 990001).
	// Retourne (vaLo, vaHi, hasVA) ; si hasVA == true, l'accès est routé vers PagePoolBuf VRAM DEFAULT.
	loadBindlessUAVVA := func(heapIdx dxil.V) (dxil.V, dxil.V, dxil.V) {
		clamped := m.Select(b, m.Cmp(b, dxil.PredULTI, heapIdx, m.I32(1000000)), heapIdx, zeroI32)
		vaTblH := sh.CreateHandleFromHeap(b, m.I32(990001), false, false, 11, 0)
		pair := sh.RawBufferLoadI32(b, vaTblH, m.Bin(b, dxil.BinShl, clamped, m.I32(3)), 3)
		hasVA := m.Bin(b, dxil.BinAnd,
			m.Cmp(b, dxil.PredNE, pair[1], zeroI32),
			m.Cmp(b, dxil.PredULTI, pair[1], m.I32(0x100)))
		return pair[0], pair[1], hasVA
	}

	// Pré-scan des SGPRs UserData (s[userBase..userBase+15]) réellement lus en entrée avant toute écriture.
	// Sur RDNA2/Xbox Series : VS/PS/CS utilisent s0..s15, Mesh/GS fusionnés réservent s0..s7 (système) et mettent UserData en s8..s23 !
	userBase := uint32(prog.Stage.UserSGPR(0))
	var userDataLiveIn [16]bool
	{
		var writtenEntry [16]bool
		inEntry := true
		markRead := func(src uint32) {
			if src >= userBase && src < userBase+16 && !writtenEntry[src-userBase] {
				userDataLiveIn[src-userBase] = true
			}
		}
		markWrite := func(dst uint32) {
			if inEntry && dst >= userBase && dst < userBase+16 {
				writtenEntry[dst-userBase] = true
			}
		}
		for _, ins := range insts {
			w0, w1 := ins.Word0, ins.Word1
			switch ins.Encoding {
			case EncSOPP:
				op := (w0 >> 16) & 0x7F
				if op == 2 || (op >= 4 && op <= 9) {
					inEntry = false
				}
			case EncSOP1:
				markRead(w0 & 0xFF)
				markWrite((w0 >> 16) & 0x7F)
			case EncSOP2:
				markRead(w0 & 0xFF)
				markRead((w0 >> 8) & 0xFF)
				markWrite((w0 >> 16) & 0x7F)
			case EncSOPK:
				op := (w0 >> 23) & 0x1F
				dst := (w0 >> 16) & 0x7F
				if op != 0x00 { // s_movk_i32 écrit sans lire
					markRead(dst)
				}
				markWrite(dst)
			case EncSOPC:
				markRead(w0 & 0xFF)
				markRead((w0 >> 8) & 0xFF)
			case EncSMEM:
				if sbase := (w0 & 0x3F) * 2; sbase < 106 {
					markRead(sbase)
					markRead(sbase + 1)
				}
				if soff := (w1 >> 25) & 0x7F; soff < 106 {
					markRead(soff)
				}
				markWrite((w0 >> 6) & 0x7F)
			case EncFLAT:
				if saddr := (w1 >> 16) & 0x7F; saddr < 106 {
					markRead(saddr)
					markRead(saddr + 1)
				}
			case EncVOP1:
				markRead(w0 & 0x1FF)
			case EncVOP2, EncVOPC:
				markRead(w0 & 0x1FF)
			case EncVOP3, EncVOP3P:
				markRead(w1 & 0x1FF)
				markRead((w1 >> 9) & 0x1FF)
				markRead((w1 >> 18) & 0x1FF)
			}
		}
	}

	// Entrées selon l'étage + UserData SGPRs mappés exactement depuis prog.Layout (FSSM : RootSlot -> FirstUserDword -> SGPR).
	// Chaque RootSlot (0..7) occupe 2 dwords fixes dans UserData[slot*2 .. slot*2+1] (offset CBV 16128..16191).
	const userDataCBOffset uint32 = 16128 // cbuffer reg 1008..1011
	loadLayoutUserData := func() bool {
		loadedAny := false
		for _, rp := range prog.Layout {
			if rp.UserSGPRs == 0 {
				continue
			}
			dstSGPR := uint32(prog.Stage.UserSGPR(rp.FirstUserDword))
			if rp.RootType == 5 || rp.RootType == 6 {
				// SM 6.6 ResourceDescriptorHeap (type=5) / SamplerDescriptorHeap (type=6) :
				// sur notre SRVHeap hôte, le heap bindless principal commence au slot 0 (offset octet 0) !
				// Ne SURTOUT PAS charger UserData[0] (offset de la Table 0, ex. 0x00F70000) ici !
				if dstSGPR < 106 {
					sReg[dstSGPR] = zeroI32
					loadedAny = true
				}
				continue
			}
			if rp.RootSlot >= 8 {
				continue
			}
			for d := uint32(0); d < rp.UserSGPRs && d < 8 && dstSGPR+d < 106; d++ {
				var udIdx uint32
				if d < 2 {
					udIdx = uint32(rp.RootSlot)*2 + d
				} else {
					udIdx = 16 + uint32(rp.RootSlot)*6 + (d - 2)
				}
				sReg[dstSGPR+d] = readCB(userDataCBOffset + udIdx*4)
				loadedAny = true
			}
		}
		return loadedAny
	}
	var meshTid dxil.V
	if stg == dxil.StageVS {
		if !loadLayoutUserData() {
			for i := 0; i < 16; i++ {
				if userDataLiveIn[i] {
					sReg[i] = readCB(userDataCBOffset + uint32(i)*4)
				}
			}
		}
		vIdx := 0
		for sigID, el := range sh.Inputs {
			for col := uint8(0); col < el.Cols && vIdx < 256; col++ {
				if el.Comp == 4 || el.Comp == 5 || el.Kind == 1 || el.Kind == 2 {
					vReg[vIdx] = sh.LoadInputI32(b, uint32(sigID), zeroI32, col)
				} else {
					vReg[vIdx] = asI32(sh.LoadInputF32(b, uint32(sigID), zeroI32, col))
				}
				vIdx++
			}
		}
	} else if stg == dxil.StagePS {
		if !loadLayoutUserData() {
			for i := 0; i < 16; i++ {
				if userDataLiveIn[i] {
					sReg[i] = readCB(userDataCBOffset + uint32(i)*4)
				}
			}
		}
		// Pré-charge SV_Position (pixel x, y, z, 1/w) dans les VGPRs d'entrée du Pixel Shader
		// selon SPI_PS_INPUT_ADDR : v2..v5 après (i, j) si le shader utilise VINTRP OU si v2/v3 sont lus
		// avant écriture alors que v0/v1 ne le sont pas (ex: passes plein écran Tonemap/Deferred/Bloom
		// où SPI_PS_INPUT_ADDR active PERSP_CENTER_ENA sur v0..v1 puis place SV_Position en v2..v5 !).
		hasVintrp := false
		var vWritten, vLiveIn [4]bool
		markVRead := func(src uint32) {
			if src >= 256 && src < 260 {
				vi := src - 256
				if !vWritten[vi] {
					vLiveIn[vi] = true
				}
			}
		}
		markVWrite := func(vd uint32) {
			if vd < 4 {
				vWritten[vd] = true
			}
		}
		for _, ins := range insts {
			if ins.Encoding == EncVINTRP {
				hasVintrp = true
				break
			}
			switch ins.Encoding {
			case EncVOP1:
				markVRead(ins.Word0 & 0x1FF)
				markVWrite((ins.Word0 >> 17) & 0xFF)
			case EncVOP2:
				markVRead(ins.Word0 & 0x1FF)
				markVRead(256 + ((ins.Word0 >> 9) & 0xFF))
				markVWrite((ins.Word0 >> 17) & 0xFF)
			case EncVOP3:
				markVRead(ins.Word1 & 0x1FF)
				markVRead((ins.Word1 >> 9) & 0x1FF)
				markVRead((ins.Word1 >> 18) & 0x1FF)
				markVWrite(ins.Word0 & 0xFF)
			}
		}
		for sigID, el := range sh.Inputs {
			if el.Kind == 3 { // SV_Position
				baseV := uint32(0)
				if hasVintrp || ((!vLiveIn[0] && !vLiveIn[1]) && (vLiveIn[2] || vLiveIn[3])) {
					baseV = 2
				}
				for col := uint8(0); col < el.Cols && baseV+uint32(col) < 256; col++ {
					vReg[baseV+uint32(col)] = asI32(sh.LoadInputF32(b, uint32(sigID), zeroI32, col))
				}
				break
			}
		}
	} else if stg == dxil.StageCS {
		// ABI matériel RDNA2 Compute : UserData mappé via prog.Layout (ex. slot=0 -> firstUD=4 -> s4),
		// puis GroupID.x/y/z placés juste après userSGPRs selon COMPUTE_PGM_RSRC2.
		userSGPRs := uint32((prog.ComputeRsrc2 >> 1) & 0x1F)
		if prog.ComputeRsrc2 != 0 {
			if !loadLayoutUserData() {
				for i := uint32(0); i < 16 && i < userSGPRs; i++ {
					if userDataLiveIn[i] {
						sReg[i] = readCB(userDataCBOffset + i*4)
					}
				}
			}
			nextS := userSGPRs
			for comp := uint32(0); comp < 3; comp++ {
				if (prog.ComputeRsrc2>>(7+comp))&1 != 0 && nextS < 106 {
					sReg[nextS] = sh.GroupID(b, comp)
					nextS++
				}
			}
		} else {
			// Repli pour tests synthétiques sans FSSM
			sReg[0] = sh.GroupID(b, 0)
			sReg[1] = sh.GroupID(b, 1)
			sReg[2] = sh.GroupID(b, 2)
			for i := 3; i < 16; i++ {
				if userDataLiveIn[i] {
					sReg[i] = readCB(userDataCBOffset + uint32(i)*4)
				}
			}
		}
		vReg[0] = sh.ThreadIDInGroup(b, 0)
		vReg[1] = sh.ThreadIDInGroup(b, 1)
		vReg[2] = sh.ThreadIDInGroup(b, 2)
	} else if stg == dxil.StageMS {
		// ABI matériel RDNA2 Mesh/NGG fusionné :
		// - s0..s7 = SGPRs système (s3 bits 24..27 = wave index dans le groupe)
		// - prog.Layout mappe chaque RootSlot (0..7) exactement dans s[8 + FirstUserDword] (ex. s16..s22 !)
		// - v0..v2 = ThreadIDInGroup, v5 = GroupID.x * 64 (MeshGroup lu via v_readfirstlane)
		vReg[0] = sh.ThreadIDInGroup(b, 0)
		vReg[1] = sh.ThreadIDInGroup(b, 1)
		vReg[2] = sh.ThreadIDInGroup(b, 2)
		meshStride := uint32(128)
		if c != nil {
			if psvPart, ok := c.Part(FourCCPSV0); ok && len(psvPart.Data) >= 52 {
				psv := psvPart.Data
				infoSz := binary.LittleEndian.Uint32(psv[0:4])
				if infoSz >= 48 && len(psv) >= 4+48 {
					vp := binary.LittleEndian.Uint32(psv[4+12 : 4+16])
					mv := vp & 0xFFFF
					mp := vp >> 16
					th := binary.LittleEndian.Uint32(psv[4+36 : 4+40])
					ms := th
					if mv > ms {
						ms = mv
					}
					if mp > ms {
						ms = mp
					}
					if ms >= 32 && ms <= 256 {
						meshStride = ms
					}
				}
			}
		}
		vReg[5] = m.Bin(b, dxil.BinMul, sh.GroupID(b, 0), m.I32(meshStride))
		waveShift := uint32(5)
		if prog.Wave64 {
			waveShift = 6
		}
		sReg[3] = m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinLShr, vReg[0], m.I32(waveShift)), m.I32(24))
		if !loadLayoutUserData() {
			for i := uint32(0); i < 16; i++ {
				if userDataLiveIn[i] && userBase+i < 106 {
					sReg[userBase+i] = readCB(userDataCBOffset + i*4)
				}
			}
		}
		meshTid = m.Bin(b, dxil.BinAnd, vReg[0], m.I32(127))
		hasPrimExport := false
		for _, ins := range insts {
			if ins.Encoding == EncEXP && ((ins.Word0>>4)&0x3F) == 20 {
				hasPrimExport = true
				break
			}
		}
		maxV := uint32(128)
		maxP := uint32(128)
		if sh.Mesh != nil {
			maxV = sh.Mesh.MaxVertices
			maxP = sh.Mesh.MaxPrimitives
		}
		primCnt := zeroI32
		if hasPrimExport {
			primCnt = m.I32(maxP)
		}
		sh.SetMeshOutputCounts(b, m.I32(maxV), primCnt)
		if hasPrimExport {
			// Pré-cull toutes les primitives à (0,0,0) dans le bloc d'entrée (comme VIctory mesh_prologue) :
			// évite les triangles parasites sur les lanes inactives.
			sh.EmitIndices(b, meshTid, zeroI32, zeroI32, zeroI32)
		}
	}

	// Mémoire partagée LDS paresseuse (addrspace 3, 8192 dwords = 32 KiB)
	var ldsGlobal dxil.V
	var ldsArrTy dxil.Ty
	hasLDS := false
	getLDSPtr := func(byteAddr dxil.V) dxil.V {
		if !hasLDS {
			ldsGlobal, ldsArrTy = sh.DeclareLDS("lds", 8192)
			hasLDS = true
		}
		dwordIdx := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, byteAddr, m.I32(2)), m.I32(8191))
		return m.Gep(b, ldsArrTy, ldsGlobal, zeroI32, dwordIdx)
	}

	// Gestionnaire de textures : les 4 premiers slots SRV distincts sont liés sur t0..t3 + s0
	// (compatibilité directe avec les textures uploadées & RT offscreen de HostD3D12),
	// les slots suivants utilisent ResourceDescriptorHeap[] + SamplerDescriptorHeap[0] (SM 6.6 Bindless).
	// Tous les handles sont créés dans sh.Entry pour garantir la dominance SSA sur tout le CFG.
	var srvSlots []uint32
	srvSlotToTexIdx := map[uint32]uint32{}
	srvSlotHandles := map[uint32]dxil.V{}
	var staticSmp, bindlessSmp dxil.V
	hasStaticSmp, hasBindlessSmp := false, false
	getTexAndSampler := func(slot uint32) (dxil.V, dxil.V) {
		texIdx, exists := srvSlotToTexIdx[slot]
		if !exists {
			texIdx = uint32(len(srvSlots))
			srvSlotToTexIdx[slot] = texIdx
			srvSlots = append(srvSlots, slot)
		}
		if texIdx < 4 {
			if !hasStaticSmp {
				staticSmp = sh.DeclareStaticSampler(sh.Entry, 0)
				hasStaticSmp = true
			}
			h, ok := srvSlotHandles[slot]
			if !ok {
				h = sh.DeclareTexture2DSRV(sh.Entry, texIdx, dxil.UserDataSpace)
				srvSlotHandles[slot] = h
			}
			return h, staticSmp
		}
		if !hasBindlessSmp {
			bindlessSmp = sh.CreateHandleFromHeap(sh.Entry, zeroI32, true, false, 14, 0)
			hasBindlessSmp = true
		}
		h, ok := srvSlotHandles[slot]
		if !ok {
			h = sh.CreateHandleFromHeap(sh.Entry, m.I32(slot), false, false, 2, 9)
			srvSlotHandles[slot] = h
		}
		return h, bindlessSmp
	}

	// Suivi non destructif des descripteurs V#/T# chargés par s_load_dwordx4/x8 :
	// capture l'index SSA exact dans ResourceDescriptorHeap[] AVANT l'écrasement éventuel de s[sbase]
	// (crucial pour HDR & Tonemap où s_load_dwordx4 s[8:11], s[8:9] et s_load_dwordx8 s[8:15], s[10:11] écrasent sbase !).
	var sDescValid [106]bool
	var sDescSlot [106]dxil.V
	nullSlotI32 := m.I32(970000)
	for i := range sDescSlot {
		sDescSlot[i] = nullSlotI32
	}
	calcBindlessSlot := func(regIdx uint32) dxil.V {
		return sDescSlot[regIdx]
	}
	// Lecture source RDNA2/GFX10 -> SSA i32
	readSrcI32 := func(src, lit uint32) dxil.V {
		switch {
		case src < 106:
			return sReg[src]
		case src == 106 || src == 107:
			return boolToI32(vcc)
		case src == 124 || src == 125:
			return zeroI32
		case src == 126 || src == 127:
			return boolToI32(execMask)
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
			v = sh.UnaryF32(b, 6, v)
		}
		if negBit {
			v = m.Bin(b, dxil.BinSub, zeroF32, v)
		}
		return v
	}

	// Conversion IEEE-754 f16 (bits bas d'un i32) -> f32 en SSA pur
	f16ToF32 := func(h dxil.V) dxil.V {
		sign := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, h, m.I32(0x8000)), m.I32(16))
		exp := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, h, m.I32(10)), m.I32(0x1F))
		mant := m.Bin(b, dxil.BinAnd, h, m.I32(0x3FF))
		exp32 := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAdd, exp, m.I32(112)), m.I32(23))
		mant32 := m.Bin(b, dxil.BinShl, mant, m.I32(13))
		norm := m.Bin(b, dxil.BinOr, sign, m.Bin(b, dxil.BinOr, exp32, mant32))
		isZero := m.Cmp(b, dxil.PredEQ, exp, zeroI32)
		return asF32(m.Select(b, isZero, sign, norm))
	}

	// Conversion f32 -> f16 (bits bas d'un i32)
	f32ToF16 := func(f dxil.V) dxil.V {
		u := asI32(f)
		sign := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, u, m.I32(16)), m.I32(0x8000))
		exp := m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, u, m.I32(23)), m.I32(0xFF)), m.I32(112))
		mant := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, u, m.I32(13)), m.I32(0x3FF))
		under := m.Cmp(b, dxil.PredSLE, exp, zeroI32)
		over := m.Cmp(b, dxil.PredSGE, exp, m.I32(31))
		packed := m.Bin(b, dxil.BinOr, sign, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinShl, exp, m.I32(10)), mant))
		packed = m.Select(b, under, sign, packed)
		return m.Select(b, over, m.Bin(b, dxil.BinOr, sign, m.I32(0x7C00)), packed)
	}

	emitVOP2 := func(op, vdst uint32, aI, bI, aF, bF dxil.V, clamp bool) bool {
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
			res = m.Bin(b, dxil.BinLShr, bI, m.Bin(b, dxil.BinAnd, aI, m.I32(31)))
		case 0x16, 0x19: // v_ashrrev_i32
			res = m.Bin(b, dxil.BinAShr, bI, m.Bin(b, dxil.BinAnd, aI, m.I32(31)))
		case 0x17, 0x1A: // v_lshlrev_b32
			res = m.Bin(b, dxil.BinShl, bI, m.Bin(b, dxil.BinAnd, aI, m.I32(31)))
		case 0x1B: // v_and_b32
			res = m.Bin(b, dxil.BinAnd, aI, bI)
		case 0x1C: // v_or_b32
			res = m.Bin(b, dxil.BinOr, aI, bI)
		case 0x1D: // v_xor_b32
			res = m.Bin(b, dxil.BinXor, aI, bI)
		case 0x25: // v_add_nc_u32
			res = m.Bin(b, dxil.BinAdd, aI, bI)
		case 0x28: // v_add_co_ci_u32 (add avec retenue vcc pour pointeurs 64-bit VGPR)
			cIn := m.Select(b, vcc, oneI32, zeroI32)
			t := m.Bin(b, dxil.BinAdd, aI, bI)
			res = m.Bin(b, dxil.BinAdd, t, cIn)
			vcc = m.Bin(b, dxil.BinOr, m.Cmp(b, dxil.PredULTI, t, aI), m.Cmp(b, dxil.PredULTI, res, t))
		case 0x26: // v_sub_nc_u32
			res = m.Bin(b, dxil.BinSub, aI, bI)
		case 0x29: // v_sub_co_ci_u32
			cIn := m.Select(b, vcc, oneI32, zeroI32)
			t := m.Bin(b, dxil.BinSub, aI, bI)
			res = m.Bin(b, dxil.BinSub, t, cIn)
			vcc = m.Bin(b, dxil.BinOr, m.Cmp(b, dxil.PredULTI, aI, bI), m.Cmp(b, dxil.PredULTI, t, cIn))
		case 0x27: // v_subrev_nc_u32
			res = m.Bin(b, dxil.BinSub, bI, aI)
		case 0x2A: // v_subrev_co_ci_u32
			cIn := m.Select(b, vcc, oneI32, zeroI32)
			t := m.Bin(b, dxil.BinSub, bI, aI)
			res = m.Bin(b, dxil.BinSub, t, cIn)
			vcc = m.Bin(b, dxil.BinOr, m.Cmp(b, dxil.PredULTI, bI, aI), m.Cmp(b, dxil.PredULTI, t, cIn))
		case 0x1F, 0x2B: // v_mac_f32 / v_fmac_f32
			res, isFloat = sh.FMA(b, aF, bF, asF32(vReg[vdst])), true
		case 0x32: // v_add_f16 (approximé en f32)
			res = f32ToF16(m.Bin(b, dxil.BinAdd, f16ToF32(aI), f16ToF32(bI)))
		case 0x33: // v_sub_f16
			res = f32ToF16(m.Bin(b, dxil.BinSub, f16ToF32(aI), f16ToF32(bI)))
		case 0x35: // v_mul_f16
			res = f32ToF16(m.Bin(b, dxil.BinMul, f16ToF32(aI), f16ToF32(bI)))
		case 0x39: // v_max_f16
			res = f32ToF16(sh.BinaryF32(b, 35, f16ToF32(aI), f16ToF32(bI)))
		case 0x3A: // v_min_f16
			res = f32ToF16(sh.BinaryF32(b, 36, f16ToF32(aI), f16ToF32(bI)))
		default:
			return false
		}
		if isFloat && clamp {
			res = sh.UnaryF32(b, 7, res)
		}
		writeV(vdst, asI32(res))
		return true
	}

	emitVOP1 := func(op, vdst uint32, aI, aF dxil.V, clamp bool) bool {
		if vdst >= 256 {
			return false
		}
		var res dxil.V
		isFloat := false
		switch op {
		case 0x00: // v_nop
			return true
		case 0x01: // v_mov_b32
			res = aI
		case 0x02: // v_readfirstlane_b32 -> WaveReadLaneFirst
			if vdst < 106 {
				sReg[vdst] = sh.WaveReadLaneFirst(b, aI)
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
		case 0x0A: // v_cvt_f16_f32
			res = f32ToF16(aF)
		case 0x0B: // v_cvt_f32_f16
			res, isFloat = f16ToF32(aI), true
		case 0x11, 0x12, 0x13, 0x14: // v_cvt_f32_ubyte0..3
			shift := (op - 0x11) * 8
			byteVal := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, m.I32(shift)), m.I32(0xFF))
			res, isFloat = m.Cast(b, dxil.CastUiToFp, byteVal, sh.T.F32), true
		case 0x20: // v_fract_f32
			fl := sh.UnaryF32(b, 27, aF)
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
		case 0x2A, 0x2B: // v_rcp_f32 / v_rcp_iflag_f32 (LLVM FDiv = opcode 4)
			res, isFloat = m.Bin(b, dxil.Bin(4), oneF32, aF), true
		case 0x2E: // v_rsq_f32
			res, isFloat = sh.UnaryF32(b, 25, aF), true
		case 0x33: // v_sqrt_f32
			res, isFloat = sh.UnaryF32(b, 24, aF), true
		case 0x35: // v_sin_f32
			res, isFloat = sh.UnaryF32(b, 13, m.Bin(b, dxil.BinMul, aF, m.F32(6.2831855))), true
		case 0x36: // v_cos_f32
			res, isFloat = sh.UnaryF32(b, 12, m.Bin(b, dxil.BinMul, aF, m.F32(6.2831855))), true
		case 0x37: // v_not_b32
			res = m.Bin(b, dxil.BinXor, aI, allOnes)
		case 0x3A: // v_ffbh_u32 -> FirstBitHi (dx.op.unaryBits.i32, op=33)
			res = sh.Op(b, "unaryBits.i32", dxil.AttrReadNone, sh.T.I32, 33, aI)
		case 0x3B: // v_ffbl_b32 -> FirstBitLo (dx.op.unaryBits.i32, op=32)
			res = sh.Op(b, "unaryBits.i32", dxil.AttrReadNone, sh.T.I32, 32, aI)
		case 0x38: // v_bfrev_b32 -> Bfrev (dx.op.unary.i32, op=30)
			res = sh.Op(b, "unary.i32", dxil.AttrReadNone, sh.T.I32, 30, aI)
		default:
			return false
		}
		if isFloat && clamp {
			res = sh.UnaryF32(b, 7, res)
		}
		writeV(vdst, asI32(res))
		return true
	}

	isCmpX := func(op uint32) bool {
		return (op >= 0x10 && op < 0x20) || (op >= 0x30 && op < 0x40) || (op >= 0x90 && op < 0xA0) || (op >= 0xD0 && op < 0xE0)
	}
	emitCmp := func(op uint32, aI, bI, aF, bF dxil.V) (dxil.V, bool) {
		low := op & 0x0F
		switch {
		case op < 0x40: // v_cmp_*_f32 (0x00..0x0F), v_cmpx_*_f32 (0x10..0x1F), f64 (0x20..0x3F)
			preds := [16]uint8{
				dxil.PredFalse, dxil.PredOLT, dxil.PredOEQ, dxil.PredOLE,
				dxil.PredOGT, dxil.PredUNE, dxil.PredOGE, dxil.PredORD,
				dxil.PredUNO, dxil.PredULT, dxil.PredUEQ, dxil.PredULE,
				dxil.PredUGT, dxil.PredUNE, dxil.PredUGE, dxil.PredTrue,
			}
			p := preds[low]
			if p == dxil.PredFalse {
				return falseB, true
			}
			if p == dxil.PredTrue {
				return trueB, true
			}
			return m.Cmp(b, p, aF, bF), true
		case (op >= 0x80 && op < 0xA0): // v_cmp_*_i32 / v_cmpx_*_i32
			switch low {
			case 0:
				return falseB, true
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
				return trueB, true
			}
		case (op >= 0xC0 && op < 0xE0): // v_cmp_*_u32 / v_cmpx_*_u32
			switch low {
			case 0:
				return falseB, true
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
				return trueB, true
			}
		}
		return falseB, false
	}

	var lowered, unsupported int
	var missing []string
	var cbDescSlot uint32
	foundCBSlot := false

	hasDSInst := false
	for _, ins := range insts {
		if ins.Encoding == EncDS && ((ins.Word0>>18)&0xFF) != 0x35 { // hors ds_swizzle_b32
			hasDSInst = true
			break
		}
	}

	// Traduction d'une instruction RDNA2/GFX10 dans le bloc courant `b`.
	// Retourne true si l'instruction est un terminateur SOPP déjà géré par le CFG.
	emitOneInst := func(ins GFX10Inst) {
		ok := false
		switch ins.Encoding {
		case EncSOPP:
			op := (ins.Word0 >> 16) & 0x7F
			if op == 0x0A && (stg == dxil.StageCS || stg == dxil.StageMS) && hasDSInst {
				// Ne jamais émettre SyncThreadGroup (bit 0) dans un bloc potentiellement divergent (exec != all-true)
				// ni dans un Mesh Shader sans LDS (où s_barrier ne sert qu'au MSG_GS_ALLOC_REQ RDNA2) :
				// un Barrier(SyncThreadGroup) dans une branche divergente provoque un deadlock/abandon du threadgroup !
				if execStaticTrue {
					sh.Barrier(b, 3)
				} else {
					sh.Barrier(b, 8) // TGSMFence mémoire seule, 100 % sûr en branche divergente
				}
			}
			ok = true

		case EncSOP1:
			op := (ins.Word0 >> 8) & 0xFF
			sdst := (ins.Word0 >> 16) & 0x7F
			ssrc0 := ins.Word0 & 0xFF
			aI := readSrcI32(ssrc0, ins.Literal)
			switch op {
			case 0x03, 0x04: // s_mov_b32 / s_mov_b64
				if sdst == 126 { // EXEC
					execMask = i32ToBool(aI)
					execStaticTrue = false
				} else if sdst < 106 {
					sReg[sdst] = aI
					if ssrc0 < 106 {
						sDescValid[sdst] = sDescValid[ssrc0]
						sDescSlot[sdst] = sDescSlot[ssrc0]
					} else {
						sDescValid[sdst] = false
					}
					if op == 0x04 && sdst+1 < 106 {
						if ssrc0+1 < 106 {
							sReg[sdst+1] = sReg[ssrc0+1]
							sDescValid[sdst+1] = sDescValid[ssrc0+1]
							sDescSlot[sdst+1] = sDescSlot[ssrc0+1]
						} else if ssrc0 >= 193 && ssrc0 <= 208 {
							sReg[sdst+1] = allOnes
							sDescValid[sdst+1] = false
						} else if ssrc0 >= 128 && ssrc0 <= 192 {
							sReg[sdst+1] = zeroI32
							sDescValid[sdst+1] = false
						} else {
							sReg[sdst+1] = aI
							sDescValid[sdst+1] = false
						}
					}
				}
				ok = true
			case 0x05, 0x06: // s_cmov_b32 / s_cmov_b64
				if sdst < 106 {
					sReg[sdst] = m.Select(b, scc, aI, sReg[sdst])
					if op == 0x06 && sdst+1 < 106 {
						hiSrc := zeroI32
						if ssrc0+1 < 106 {
							hiSrc = sReg[ssrc0+1]
						} else if ssrc0 >= 193 && ssrc0 <= 208 {
							hiSrc = allOnes
						}
						sReg[sdst+1] = m.Select(b, scc, hiSrc, sReg[sdst+1])
					}
				}
				ok = true
			case 0x07, 0x08: // s_not_b32 / s_not_b64
				inv := m.Bin(b, dxil.BinXor, aI, allOnes)
				if sdst == 126 {
					execMask = m.Bin(b, dxil.BinXor, execMask, trueB)
					execStaticTrue = false
				} else if sdst < 106 {
					sReg[sdst] = inv
				}
				ok = true
			case 0x09, 0x0A: // s_wqm_b32 / s_wqm_b64
				if sdst < 106 {
					sReg[sdst] = aI
				}
				ok = true
			case 0x0B: // s_brev_b32
				if sdst < 106 {
					sReg[sdst] = sh.Op(b, "unary.i32", dxil.AttrReadNone, sh.T.I32, 30, aI)
				}
				ok = true
			case 0x0D, 0x0E: // s_bcnt0_i32_b32 / s_bcnt0_i32_b64 -> Countbits(~a)
				if sdst < 106 {
					sReg[sdst] = sh.UnaryBitsI32(b, 31, m.Bin(b, dxil.BinXor, aI, allOnes))
					scc = m.Cmp(b, dxil.PredNE, sReg[sdst], zeroI32)
				}
				ok = true
			case 0x0F, 0x10: // s_bcnt1_i32_b32 / s_bcnt1_i32_b64 -> WaveActiveCountBits / Countbits (op=31)
				if sdst < 106 {
					if stg == dxil.StageCS && ssrc0 == 126 {
						sReg[sdst] = sh.UnaryBitsI32(b, 31, sh.WaveActiveBallot(b, execMask))
					} else if stg == dxil.StageCS && ssrc0 == 106 {
						sReg[sdst] = sh.UnaryBitsI32(b, 31, sh.WaveActiveBallot(b, vcc))
					} else {
						sReg[sdst] = sh.UnaryBitsI32(b, 31, aI)
					}
					scc = m.Cmp(b, dxil.PredNE, sReg[sdst], zeroI32)
				}
				ok = true
			case 0x13, 0x14: // s_ff1_i32_b32 / s_ff1_i32_b64 -> FirstBitLo (op=32)
				if sdst < 106 {
					srcV := aI
					if stg == dxil.StageCS && ssrc0 == 126 {
						srcV = sh.WaveActiveBallot(b, execMask)
					} else if stg == dxil.StageCS && ssrc0 == 106 {
						srcV = sh.WaveActiveBallot(b, vcc)
					}
					sReg[sdst] = sh.Op(b, "unaryBits.i32", dxil.AttrReadNone, sh.T.I32, 32, srcV)
				}
				ok = true
			case 0x15: // s_flbit_i32_b32 -> FirstBitHi (op=33)
				if sdst < 106 {
					sReg[sdst] = sh.Op(b, "unaryBits.i32", dxil.AttrReadNone, sh.T.I32, 33, aI)
				}
				ok = true
			case 0x19: // s_sext_i32_i8
				if sdst < 106 {
					sReg[sdst] = m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, aI, m.I32(24)), m.I32(24))
				}
				ok = true
			case 0x1A: // s_sext_i32_i16
				if sdst < 106 {
					sReg[sdst] = m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, aI, m.I32(16)), m.I32(16))
				}
				ok = true
			case 0x34: // s_abs_i32 (GFX10 = 0x34)
				if sdst < 106 {
					neg := m.Bin(b, dxil.BinSub, zeroI32, aI)
					sReg[sdst] = m.Select(b, m.Cmp(b, dxil.PredSLT, aI, zeroI32), neg, aI)
					scc = m.Cmp(b, dxil.PredNE, sReg[sdst], zeroI32)
				}
				ok = true
			case 0x24, 0x3C: // s_and_saveexec_b64 (0x24) / s_and_saveexec_b32 (0x3C)
				if sdst < 106 {
					sReg[sdst] = boolToI32(execMask)
				}
				execMask = m.Bin(b, dxil.BinAnd, execMask, i32ToBool(aI))
				execStaticTrue = false
				scc = execMask
				ok = true
			case 0x25, 0x3D: // s_or_saveexec_b64 (0x25) / s_or_saveexec_b32 (0x3D)
				if sdst < 106 {
					sReg[sdst] = boolToI32(execMask)
				}
				execMask = m.Bin(b, dxil.BinOr, execMask, i32ToBool(aI))
				execStaticTrue = false
				scc = execMask
				ok = true
			case 0x26, 0x3E: // s_xor_saveexec_b64 (0x26) / s_xor_saveexec_b32 (0x3E)
				if sdst < 106 {
					sReg[sdst] = boolToI32(execMask)
				}
				execMask = m.Bin(b, dxil.BinXor, execMask, i32ToBool(aI))
				execStaticTrue = false
				scc = execMask
				ok = true
			case 0x27, 0x3F: // s_andn2_saveexec_b64 (0x27) / s_andn2_saveexec_b32 (0x3F)
				if sdst < 106 {
					sReg[sdst] = boolToI32(execMask)
				}
				execMask = m.Bin(b, dxil.BinAnd, i32ToBool(aI), m.Bin(b, dxil.BinXor, execMask, trueB))
				execStaticTrue = false
				scc = execMask
				ok = true
			case 0x39, 0x46: // s_andn1_wrexec_b64 (0x39) / s_andn1_wrexec_b32 (0x46)
				execMask = m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinXor, i32ToBool(aI), trueB), execMask)
				if sdst < 106 {
					sReg[sdst] = boolToI32(execMask)
				}
				execStaticTrue = false
				scc = execMask
				ok = true
			case 0x3A, 0x47: // s_andn2_wrexec_b64 (0x3A) / s_andn2_wrexec_b32 (0x47)
				execMask = m.Bin(b, dxil.BinAnd, i32ToBool(aI), m.Bin(b, dxil.BinXor, execMask, trueB))
				if sdst < 106 {
					sReg[sdst] = boolToI32(execMask)
				}
				execStaticTrue = false
				scc = execMask
				ok = true
			default:
				if sdst >= 106 {
					ok = true
				}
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
				case 0x02: // s_cmpk_eq_i32
					scc = m.Cmp(b, dxil.PredEQ, sReg[sdst], m.I32(uint32(simm)))
					ok = true
				case 0x0F: // s_addk_i32
					sReg[sdst] = m.Bin(b, dxil.BinAdd, sReg[sdst], m.I32(uint32(simm)))
					scc = m.Cmp(b, dxil.PredNE, sReg[sdst], zeroI32)
					ok = true
				case 0x10: // s_mulk_i32
					sReg[sdst] = m.Bin(b, dxil.BinMul, sReg[sdst], m.I32(uint32(simm)))
					ok = true
				case 0x14, 0x15: // s_setreg_b32 / s_setreg_imm32_b32
					ok = true
				}
			}

		case EncSOP2:
			op := (ins.Word0 >> 23) & 0x7F
			sdst := (ins.Word0 >> 16) & 0x7F
			aI := readSrcI32(ins.Word0&0xFF, ins.Literal)
			bI := readSrcI32((ins.Word0>>8)&0xFF, ins.Literal)
			var res dxil.V
			switch op {
			case 0x00: // s_add_u32 (met SCC = retenue non signée pour s_addc_u32 !)
				res, ok = m.Bin(b, dxil.BinAdd, aI, bI), true
				scc = m.Cmp(b, dxil.PredULTI, res, aI)
			case 0x02: // s_add_i32
				res, ok = m.Bin(b, dxil.BinAdd, aI, bI), true
			case 0x01: // s_sub_u32 (met SCC = emprunt non signé pour s_subb_u32 !)
				res, ok = m.Bin(b, dxil.BinSub, aI, bI), true
				scc = m.Cmp(b, dxil.PredULTI, aI, bI)
			case 0x03: // s_sub_i32
				res, ok = m.Bin(b, dxil.BinSub, aI, bI), true
			case 0x04: // s_addc_u32 (add 64-bit partie haute avec retenue SCC)
				cIn := m.Select(b, scc, oneI32, zeroI32)
				t := m.Bin(b, dxil.BinAdd, aI, bI)
				res, ok = m.Bin(b, dxil.BinAdd, t, cIn), true
				scc = m.Bin(b, dxil.BinOr, m.Cmp(b, dxil.PredULTI, t, aI), m.Cmp(b, dxil.PredULTI, res, t))
			case 0x05: // s_subb_u32 (sub 64-bit partie haute avec emprunt SCC)
				cIn := m.Select(b, scc, oneI32, zeroI32)
				t := m.Bin(b, dxil.BinSub, aI, bI)
				res, ok = m.Bin(b, dxil.BinSub, t, cIn), true
				scc = m.Bin(b, dxil.BinOr, m.Cmp(b, dxil.PredULTI, aI, bI), m.Cmp(b, dxil.PredULTI, t, cIn))
			case 0x06: // s_min_i32
				res, ok = m.Select(b, m.Cmp(b, dxil.PredSLT, aI, bI), aI, bI), true
			case 0x07: // s_min_u32
				res, ok = m.Select(b, m.Cmp(b, dxil.PredULTI, aI, bI), aI, bI), true
			case 0x08: // s_max_i32
				res, ok = m.Select(b, m.Cmp(b, dxil.PredSGT, aI, bI), aI, bI), true
			case 0x09: // s_max_u32
				res, ok = m.Select(b, m.Cmp(b, dxil.PredUGTI, aI, bI), aI, bI), true
			case 0x0A: // s_cselect_b32
				res, ok = m.Select(b, scc, aI, bI), true
			case 0x0B: // s_cselect_b64
				res, ok = m.Select(b, scc, aI, bI), true
				if sdst+1 < 106 {
					s0 := ins.Word0 & 0xFF
					s1 := (ins.Word0 >> 8) & 0xFF
					hiA, hiB := zeroI32, zeroI32
					if s0+1 < 106 {
						hiA = sReg[s0+1]
					} else if s0 >= 193 && s0 <= 208 {
						hiA = allOnes
					}
					if s1+1 < 106 {
						hiB = sReg[s1+1]
					} else if s1 >= 193 && s1 <= 208 {
						hiB = allOnes
					}
					sReg[sdst+1] = m.Select(b, scc, hiA, hiB)
				}
			case 0x0E, 0x0F: // s_and_b32 / b64
				res, ok = m.Bin(b, dxil.BinAnd, aI, bI), true
			case 0x10, 0x11: // s_or_b32 / b64
				res, ok = m.Bin(b, dxil.BinOr, aI, bI), true
			case 0x12, 0x13: // s_xor_b32 / b64
				res, ok = m.Bin(b, dxil.BinXor, aI, bI), true
			case 0x14, 0x15: // s_andn2_b32 / b64
				res, ok = m.Bin(b, dxil.BinAnd, aI, m.Bin(b, dxil.BinXor, bI, allOnes)), true
			case 0x16, 0x17: // s_orn2_b32 / b64
				res, ok = m.Bin(b, dxil.BinOr, aI, m.Bin(b, dxil.BinXor, bI, allOnes)), true
			case 0x18, 0x19: // s_nand_b32 / b64
				res, ok = m.Bin(b, dxil.BinXor, m.Bin(b, dxil.BinAnd, aI, bI), allOnes), true
			case 0x1A, 0x1B: // s_nor_b32 / b64
				res, ok = m.Bin(b, dxil.BinXor, m.Bin(b, dxil.BinOr, aI, bI), allOnes), true
			case 0x1C, 0x1D: // s_xnor_b32 / b64 (GFX10/RDNA2)
				res, ok = m.Bin(b, dxil.BinXor, m.Bin(b, dxil.BinXor, aI, bI), allOnes), true
			case 0x1E, 0x1F: // s_lshl_b32 / b64 (GFX10/RDNA2)
				res, ok = m.Bin(b, dxil.BinShl, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), true
			case 0x20, 0x21: // s_lshr_b32 / b64 (GFX10/RDNA2)
				res, ok = m.Bin(b, dxil.BinLShr, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), true
			case 0x22, 0x23: // s_ashr_i32 / i64 (GFX10/RDNA2)
				res, ok = m.Bin(b, dxil.BinAShr, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), true
			case 0x24, 0x25: // s_bfm_b32 / b64 : ((1 << (a & 31)) - 1) << (b & 31)
				wBits := m.Bin(b, dxil.BinAnd, aI, m.I32(31))
				oBits := m.Bin(b, dxil.BinAnd, bI, m.I32(31))
				mask := m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinShl, oneI32, wBits), oneI32)
				res, ok = m.Bin(b, dxil.BinShl, mask, oBits), true
			case 0x32: // s_pack_ll_b32_b16
				lo := m.Bin(b, dxil.BinAnd, aI, m.I32(0xFFFF))
				hi := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, bI, m.I32(0xFFFF)), m.I32(16))
				res, ok = m.Bin(b, dxil.BinOr, lo, hi), true
			case 0x33: // s_pack_lh_b32_b16
				lo := m.Bin(b, dxil.BinAnd, aI, m.I32(0xFFFF))
				hi := m.Bin(b, dxil.BinAnd, bI, m.I32(0xFFFF0000))
				res, ok = m.Bin(b, dxil.BinOr, lo, hi), true
			case 0x34: // s_pack_hh_b32_b16
				lo := m.Bin(b, dxil.BinLShr, aI, m.I32(16))
				hi := m.Bin(b, dxil.BinAnd, bI, m.I32(0xFFFF0000))
				res, ok = m.Bin(b, dxil.BinOr, lo, hi), true
			case 0x27, 0x28: // s_bfe_u32 / s_bfe_i32 (extrait width bits à offset : indispensable pour waveIdx & numPrims Mesh !)
				offBits := m.Bin(b, dxil.BinAnd, bI, m.I32(31))
				wBits := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, bI, m.I32(16)), m.I32(0x7F))
				wClamped := m.Select(b, m.Cmp(b, dxil.PredULTI, wBits, m.I32(32)), wBits, m.I32(31))
				mask := m.Select(b, m.Cmp(b, dxil.PredUGEI, wBits, m.I32(32)), allOnes,
					m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinShl, oneI32, wClamped), oneI32))
				res, ok = m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, offBits), mask), true
			case 0x26, 0x2C: // s_mul_i32 (GFX10 = 0x26, GCN = 0x2C)
				res, ok = m.Bin(b, dxil.BinMul, aI, bI), true
			case 0x2E, 0x2F, 0x30, 0x31: // s_lshl1..4_add_u32
				shAmt := op - 0x2E + 1
				res, ok = m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinShl, aI, m.I32(shAmt)), bI), true
			case 0x35: // s_mul_hi_u32
				sh.Flags |= dxil.FlagInt64
				a64 := m.Cast(b, dxil.CastZExt, aI, sh.T.I64)
				b64 := m.Cast(b, dxil.CastZExt, bI, sh.T.I64)
				prod := m.Bin(b, dxil.BinMul, a64, b64)
				res, ok = m.Cast(b, dxil.CastTrunc, m.Bin(b, dxil.BinLShr, prod, m.IntConst(sh.T.I64, 32)), sh.T.I32), true
			case 0x36: // s_mul_hi_i32
				sh.Flags |= dxil.FlagInt64
				a64 := m.Cast(b, dxil.CastSExt, aI, sh.T.I64)
				b64 := m.Cast(b, dxil.CastSExt, bI, sh.T.I64)
				prod := m.Bin(b, dxil.BinMul, a64, b64)
				res, ok = m.Cast(b, dxil.CastTrunc, m.Bin(b, dxil.BinLShr, prod, m.IntConst(sh.T.I64, 32)), sh.T.I32), true
			}
			if ok {
				if sdst == 126 {
					execMask = i32ToBool(res)
					execStaticTrue = false
				} else if sdst < 106 {
					sReg[sdst] = res
				}
				// Met à jour SCC fidèlement sur les opérations arithmétiques/bit à bit RDNA2
				// (essentiel pour les compteurs de boucles s_sub_i32 / s_and_b64 + s_cbranch_scc0/1)
				switch op {
				case 0x00: // s_add_u32 : SCC = carry (res < aI)
					scc = m.Cmp(b, dxil.PredULTI, res, aI)
				case 0x01: // s_sub_u32 : SCC = borrow (bI > aI)
					scc = m.Cmp(b, dxil.PredUGTI, bI, aI)
				case 0x02, 0x03, 0x0E, 0x0F, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1A, 0x1B, 0x1C, 0x1D, 0x1E, 0x1F, 0x20, 0x21, 0x22, 0x23, 0x27, 0x28:
					scc = m.Cmp(b, dxil.PredNE, res, zeroI32)
				case 0x06, 0x07: // s_min_i32 / u32
					scc = m.Cmp(b, dxil.PredEQ, res, aI)
				case 0x08, 0x09: // s_max_i32 / u32
					scc = m.Cmp(b, dxil.PredEQ, res, aI)
				}
			}

		case EncSOPC:
			op := (ins.Word0 >> 16) & 0x7F
			aI := readSrcI32(ins.Word0&0xFF, ins.Literal)
			bI := readSrcI32((ins.Word0>>8)&0xFF, ins.Literal)
			switch op {
			case 0x00, 0x06:
				scc, ok = m.Cmp(b, dxil.PredEQ, aI, bI), true
			case 0x01, 0x07:
				scc, ok = m.Cmp(b, dxil.PredNE, aI, bI), true
			case 0x02:
				scc, ok = m.Cmp(b, dxil.PredSGT, aI, bI), true
			case 0x03:
				scc, ok = m.Cmp(b, dxil.PredSGE, aI, bI), true
			case 0x04:
				scc, ok = m.Cmp(b, dxil.PredSLT, aI, bI), true
			case 0x05:
				scc, ok = m.Cmp(b, dxil.PredSLE, aI, bI), true
			case 0x08:
				scc, ok = m.Cmp(b, dxil.PredUGTI, aI, bI), true
			case 0x09:
				scc, ok = m.Cmp(b, dxil.PredUGEI, aI, bI), true
			case 0x0A:
				scc, ok = m.Cmp(b, dxil.PredULTI, aI, bI), true
			case 0x0B:
				scc, ok = m.Cmp(b, dxil.PredULEI, aI, bI), true
			case 0x0C: // s_bitcmp0_b32
				bit := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), oneI32)
				scc, ok = m.Cmp(b, dxil.PredEQ, bit, zeroI32), true
			case 0x0D: // s_bitcmp1_b32
				bit := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), oneI32)
				scc, ok = m.Cmp(b, dxil.PredNE, bit, zeroI32), true
			}

		case EncVOP1:
			op := (ins.Word0 >> 9) & 0xFF
			vdst := (ins.Word0 >> 17) & 0xFF
			src0 := ins.Word0 & 0x1FF
			if src0 == 0xF9 { // SDWA (Sub-Dword Addressing, 8 octets)
				w1 := ins.Word1
				s0Reg := w1 & 0xFF
				s0IsSGPR := (w1>>23)&1 != 0
				var raw dxil.V
				if s0IsSGPR {
					raw = readSrcI32(s0Reg, 0)
				} else {
					raw = vReg[s0Reg]
				}
				src0Sel := (w1 >> 16) & 0x7
				src0Sext := (w1>>19)&1 != 0
				switch src0Sel {
				case 0, 1, 2, 3: // BYTE_0..3
					shAmt := src0Sel * 8
					if src0Sext {
						raw = m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, raw, m.I32(24-shAmt)), m.I32(24))
					} else {
						raw = m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, raw, m.I32(shAmt)), m.I32(0xFF))
					}
				case 4, 5: // WORD_0..1
					shAmt := (src0Sel - 4) * 16
					if src0Sext {
						raw = m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, raw, m.I32(16-shAmt)), m.I32(16))
					} else {
						raw = m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, raw, m.I32(shAmt)), m.I32(0xFFFF))
					}
				}
				aF := applyF32Mod(asF32(raw), (w1>>21)&1 != 0, (w1>>20)&1 != 0)
				clamp := (w1>>13)&1 != 0
				ok = emitVOP1(op, vdst, raw, aF, clamp)
			} else if src0 == 0xFA || src0 == 0xE9 || src0 == 0xEA { // DPP16 / DPP8
				raw := vReg[ins.Word1&0xFF]
				ok = emitVOP1(op, vdst, raw, asF32(raw), false)
			} else {
				ok = emitVOP1(op, vdst, readSrcI32(src0, ins.Literal), readSrcF32(src0, ins.Literal), false)
			}

		case EncVOP2:
			op := (ins.Word0 >> 25) & 0x3F
			vdst := (ins.Word0 >> 17) & 0xFF
			vsrc1 := (ins.Word0 >> 9) & 0xFF
			src0 := ins.Word0 & 0x1FF
			if src0 == 0xF9 { // SDWA
				w1 := ins.Word1
				s0Reg := w1 & 0xFF
				var aI dxil.V
				if (w1>>23)&1 != 0 {
					aI = readSrcI32(s0Reg, 0)
				} else {
					aI = vReg[s0Reg]
				}
				bI := vReg[vsrc1]
				if (w1>>31)&1 != 0 {
					bI = readSrcI32(vsrc1, 0)
				}
				extractSDWA := func(v dxil.V, sel uint32, sext bool) dxil.V {
					switch sel {
					case 0, 1, 2, 3:
						shAmt := sel * 8
						if sext {
							return m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, v, m.I32(24-shAmt)), m.I32(24))
						}
						return m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, v, m.I32(shAmt)), m.I32(0xFF))
					case 4, 5:
						shAmt := (sel - 4) * 16
						if sext {
							return m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, v, m.I32(16-shAmt)), m.I32(16))
						}
						return m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, v, m.I32(shAmt)), m.I32(0xFFFF))
					default:
						return v
					}
				}
				aI = extractSDWA(aI, (w1>>16)&0x7, (w1>>19)&1 != 0)
				bI = extractSDWA(bI, (w1>>24)&0x7, (w1>>27)&1 != 0)
				aF := applyF32Mod(asF32(aI), (w1>>21)&1 != 0, (w1>>20)&1 != 0)
				bF := applyF32Mod(asF32(bI), (w1>>29)&1 != 0, (w1>>28)&1 != 0)
				ok = emitVOP2(op, vdst, aI, bI, aF, bF, (w1>>13)&1 != 0)
			} else if src0 == 0xFA || src0 == 0xE9 || src0 == 0xEA { // DPP16 / DPP8
				aI := vReg[ins.Word1&0xFF]
				ok = emitVOP2(op, vdst, aI, vReg[vsrc1], asF32(aI), asF32(vReg[vsrc1]), false)
			} else {
				switch op {
				case 0x20, 0x23, 0x2C: // v_madmk_f32 / v_fmamk_f32 (GFX10)
					writeV(vdst, asI32(sh.FMA(b, readSrcF32(src0, ins.Literal), asF32(m.I32(ins.Literal)), asF32(vReg[vsrc1]))))
					ok = true
				case 0x21, 0x24, 0x2D: // v_madak_f32 / v_fmaak_f32 (GFX10)
					writeV(vdst, asI32(sh.FMA(b, readSrcF32(src0, ins.Literal), asF32(vReg[vsrc1]), asF32(m.I32(ins.Literal)))))
					ok = true
				case 0x2F: // v_cvt_pkrtz_f16_f32 (GFX10 — pack 2x f32 -> 2x f16 pour EXP compr=1 de TOUS les Pixel Shaders!)
					lo := f32ToF16(readSrcF32(src0, ins.Literal))
					hi := m.Bin(b, dxil.BinShl, f32ToF16(asF32(vReg[vsrc1])), m.I32(16))
					writeV(vdst, m.Bin(b, dxil.BinOr, lo, hi))
					ok = true
				default:
					ok = emitVOP2(op, vdst, readSrcI32(src0, ins.Literal), vReg[vsrc1], readSrcF32(src0, ins.Literal), asF32(vReg[vsrc1]), false)
				}
			}

		case EncVOPC:
			op := (ins.Word0 >> 17) & 0xFF
			vsrc1 := (ins.Word0 >> 9) & 0xFF
			src0 := ins.Word0 & 0x1FF
			if cVal, cok := emitCmp(op, readSrcI32(src0, ins.Literal), vReg[vsrc1], readSrcF32(src0, ins.Literal), asF32(vReg[vsrc1])); cok {
				if isCmpX(op) {
					execMask = m.Bin(b, dxil.BinAnd, execMask, cVal)
					execStaticTrue = false
				} else {
					vcc = cVal
				}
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
			case op < 0x100: // VOP3 v_cmp_* / v_cmpx_*
				if cVal, cok := emitCmp(op, aI, bI, aF, bF); cok {
					if isCmpX(op) {
						execMask = m.Bin(b, dxil.BinAnd, execMask, cVal)
						execStaticTrue = false
					}
					if vdst == 106 {
						vcc = cVal
					} else if vdst < 106 {
						sReg[vdst] = boolToI32(cVal)
					}
					ok = true
				}
			case op == 0x101: // v_cndmask_b32 en VOP3 : condition = src2 (cI), PAS vcc !
				// En VOP2 (op=0x01), la condition est implicitement vcc ; en VOP3 (op=0x101), c'est src2 (cI) !
				// Ignorer src2 cassait TOUS les select/culling Mesh/PS/CS (y compris EXP PRIM dans les Mesh Shaders).
				selA, selB := aI, bI
				if absMask != 0 || negMask != 0 {
					selA, selB = asI32(aF), asI32(bF)
				}
				writeV(vdst, m.Select(b, i32ToBool(cI), selB, selA))
				ok = true
			case op == 0x128: // v_add_co_ci_u32 en VOP3 : carry-in = src2 (cI)
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinAdd, aI, bI), m.Select(b, i32ToBool(cI), oneI32, zeroI32)))
				ok = true
			case op >= 0x100 && op < 0x140:
				ok = emitVOP2(op-0x100, vdst, aI, bI, aF, bF, clamp)
			case op >= 0x180 && op < 0x200:
				ok = emitVOP1(op-0x180, vdst, aI, aF, clamp)
			case op == 0x140 || op == 0x141 || op == 0x14B || op == 0x16B: // v_mad_legacy_f32 / v_mad_f32 / v_fma_f32 (GFX10 = 0x14B !)
				res := sh.FMA(b, aF, bF, cF)
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				writeV(vdst, asI32(res))
				ok = true
			case op == 0x142 || op == 0x143: // v_mad_i32_i24 / v_mad_u32_u24
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinMul, aI, bI), cI))
				ok = true
			case op == 0x36F: // v_add3_u32 (GFX10)
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinAdd, aI, bI), cI))
				ok = true
			case op == 0x344: // v_perm_b32 (GFX10 : permute 4 octets depuis {aI=hi, bI=lo} selon cI)
				res := zeroI32
				for bi := uint32(0); bi < 4; bi++ {
					sel := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, cI, m.I32(bi*8)), m.I32(0xFF))
					// 0..3 = octets de bI, 4..7 = octets de aI, 0x0C = 0x00, 0x0D+ = 0xFF
					byteLo := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, bI, m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, sel, m.I32(3)), m.I32(3))), m.I32(0xFF))
					byteHi := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, sel, m.I32(3)), m.I32(3))), m.I32(0xFF))
					picked := m.Select(b, m.Cmp(b, dxil.PredULTI, sel, m.I32(4)), byteLo, byteHi)
					picked = m.Select(b, m.Cmp(b, dxil.PredEQ, sel, m.I32(0x0C)), zeroI32, picked)
					picked = m.Select(b, m.Cmp(b, dxil.PredUGEI, sel, m.I32(0x0D)), m.I32(0xFF), picked)
					if bi > 0 {
						picked = m.Bin(b, dxil.BinShl, picked, m.I32(bi*8))
					}
					res = m.Bin(b, dxil.BinOr, res, picked)
				}
				writeV(vdst, res)
				ok = true
			case op == 0x345: // v_xad_u32 (GFX10) : (a ^ b) + c
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinXor, aI, bI), cI))
				ok = true
			case op == 0x347: // v_add_lshl_u32 (GFX10) : (a + b) << (c & 31)
				writeV(vdst, m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAdd, aI, bI), m.Bin(b, dxil.BinAnd, cI, m.I32(31))))
				ok = true
			case op == 0x377 || op == 0x378: // v_permlane16_b32 / v_permlanex16_b32 (Wave32 cross-lane permute / WavePrefixSum !)
				lane := sh.WaveGetLaneIndex(b)
				rowBase := m.Bin(b, dxil.BinAnd, lane, m.I32(16))
				if op == 0x378 {
					rowBase = m.Bin(b, dxil.BinXor, rowBase, m.I32(16))
				}
				local := m.Bin(b, dxil.BinAnd, lane, m.I32(15))
				selWord := m.Select(b, m.Cmp(b, dxil.PredULTI, local, m.I32(8)), bI, cI)
				shAmt := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, local, m.I32(7)), m.I32(2))
				idx := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, selWord, shAmt), m.I32(15))
				srcLane := m.Bin(b, dxil.BinOr, rowBase, idx)
				writeV(vdst, sh.WaveReadLaneAt(b, aI, srcLane))
				ok = true
			case op == 0x370: // v_lshl_or_b32 (GFX10) : (a << (b & 31)) | c
				writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinShl, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), cI))
				ok = true
			case op == 0x371: // v_and_or_b32 (GFX10) : (a & b) | c
				writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinAnd, aI, bI), cI))
				ok = true
			case op == 0x372: // v_or3_b32 (GFX10) : a | b | c
				writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinOr, aI, bI), cI))
				ok = true
			case op == 0x158: // v_med3_f32
				minAB := sh.BinaryF32(b, 36, aF, bF)
				maxAB := sh.BinaryF32(b, 35, aF, bF)
				res := sh.BinaryF32(b, 35, minAB, sh.BinaryF32(b, 36, maxAB, cF))
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				writeV(vdst, asI32(res))
				ok = true
			case op == 0x169: // v_mul_lo_u32
				writeV(vdst, m.Bin(b, dxil.BinMul, aI, bI))
				ok = true
			case op == 0x16A: // v_mul_hi_u32
				sh.Flags |= dxil.FlagInt64
				a64 := m.Cast(b, dxil.CastZExt, aI, sh.T.I64)
				b64 := m.Cast(b, dxil.CastZExt, bI, sh.T.I64)
				prod := m.Bin(b, dxil.BinMul, a64, b64)
				hi := m.Cast(b, dxil.CastTrunc, m.Bin(b, dxil.BinLShr, prod, m.IntConst(sh.T.I64, 32)), sh.T.I32)
				writeV(vdst, hi)
				ok = true
			case op == 0x16C: // v_mul_hi_i32
				sh.Flags |= dxil.FlagInt64
				a64 := m.Cast(b, dxil.CastSExt, aI, sh.T.I64)
				b64 := m.Cast(b, dxil.CastSExt, bI, sh.T.I64)
				prod := m.Bin(b, dxil.BinMul, a64, b64)
				hi := m.Cast(b, dxil.CastTrunc, m.Bin(b, dxil.BinLShr, prod, m.IntConst(sh.T.I64, 32)), sh.T.I32)
				writeV(vdst, hi)
				ok = true
			case op == 0x2F5, op == 0x2F6: // v_cvt_pk_u16_u32 / v_cvt_pk_i16_i32
				lo := m.Bin(b, dxil.BinAnd, aI, m.I32(0xFFFF))
				hi := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, bI, m.I32(0xFFFF)), m.I32(16))
				writeV(vdst, m.Bin(b, dxil.BinOr, lo, hi))
				ok = true
			case op == 0x346: // v_lshl_add_u32 : (src0 << (src1 & 31)) + src2 (calcul pixelX/Y en CS et threadID en MS !)
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinShl, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), cI))
				ok = true
			case op == 0x148 || op == 0x149: // v_bfe_u32 / v_bfe_i32
				shAmt := m.Bin(b, dxil.BinAnd, bI, m.I32(31))
				wAmt := m.Bin(b, dxil.BinAnd, cI, m.I32(31))
				mask := m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinShl, oneI32, wAmt), oneI32)
				writeV(vdst, m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, shAmt), mask))
				ok = true
			case op == 0x14A: // v_bfi_b32
				writeV(vdst, m.Bin(b, dxil.BinOr,
					m.Bin(b, dxil.BinAnd, aI, bI),
					m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinXor, aI, allOnes), cI)))
				ok = true
			case op == 0x14E: // v_alignbit_b32
				shAmt := m.Bin(b, dxil.BinAnd, cI, m.I32(31))
				invSh := m.Bin(b, dxil.BinSub, m.I32(32), shAmt)
				lo := m.Bin(b, dxil.BinLShr, bI, shAmt)
				hi := m.Bin(b, dxil.BinShl, aI, invSh)
				writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredEQ, shAmt, zeroI32), bI, m.Bin(b, dxil.BinOr, lo, hi)))
				ok = true
			case op == 0x14F: // v_alignbyte_b32
				shAmt := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, cI, m.I32(3)), m.I32(3))
				invSh := m.Bin(b, dxil.BinSub, m.I32(32), shAmt)
				lo := m.Bin(b, dxil.BinLShr, bI, shAmt)
				hi := m.Bin(b, dxil.BinShl, aI, invSh)
				writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredEQ, shAmt, zeroI32), bI, m.Bin(b, dxil.BinOr, lo, hi)))
				ok = true
			case op == 0x2F4: // v_cvt_pkrtz_f16_f32
				lo := f32ToF16(aF)
				hi := m.Bin(b, dxil.BinShl, f32ToF16(bF), m.I32(16))
				writeV(vdst, m.Bin(b, dxil.BinOr, lo, hi))
				ok = true
			case op == 0x30F: // v_add_co_u32 (écrit aussi la retenue dans vcc pour arithmétique 64-bit)
				sum := m.Bin(b, dxil.BinAdd, aI, bI)
				vcc = m.Cmp(b, dxil.PredULTI, sum, aI)
				writeV(vdst, sum)
				ok = true
			case op == 0x360: // v_writelane_b32 (écrit aI dans la lane bI de vdst)
				if stg == dxil.StageCS {
					lane := sh.WaveGetLaneIndex(b)
					writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredEQ, lane, m.Bin(b, dxil.BinAnd, bI, m.I32(63))), aI, vReg[vdst]))
				} else {
					writeV(vdst, aI)
				}
				ok = true
			case op == 0x361: // v_readlane_b32 (lit aI depuis la lane bI dans SGPR vdst)
				if vdst < 106 {
					if stg == dxil.StageCS {
						sReg[vdst] = sh.WaveReadLaneAt(b, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(63)))
					} else {
						sReg[vdst] = aI
					}
				}
				ok = true
			case op == 0x311 || op == 0x365 || op == 0x389: // v_mbcnt_lo_u32_b32 (GFX10 = 0x365 : countbits(a & ((1<<lane)-1)) + b)
				lane := zeroI32
				if stg == dxil.StageCS {
					lane = sh.WaveGetLaneIndex(b)
				} else if stg == dxil.StageMS {
					laneMask := uint32(31)
					if prog.Wave64 {
						laneMask = 63
					}
					lane = m.Bin(b, dxil.BinAnd, sh.ThreadIDInGroup(b, 0), m.I32(laneMask))
				}
				loMask := m.Select(b, m.Cmp(b, dxil.PredULTI, lane, m.I32(32)),
					m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinShl, oneI32, m.Bin(b, dxil.BinAnd, lane, m.I32(31))), oneI32),
					allOnes)
				loCnt := sh.UnaryBitsI32(b, 31, m.Bin(b, dxil.BinAnd, aI, loMask))
				writeV(vdst, m.Bin(b, dxil.BinAdd, loCnt, bI))
				ok = true
			case op == 0x312 || op == 0x366 || op == 0x38A: // v_mbcnt_hi_u32_b32 (GFX10 = 0x366)
				lane := zeroI32
				if stg == dxil.StageCS {
					lane = sh.WaveGetLaneIndex(b)
				} else if stg == dxil.StageMS {
					laneMask := uint32(31)
					if prog.Wave64 {
						laneMask = 63
					}
					lane = m.Bin(b, dxil.BinAnd, sh.ThreadIDInGroup(b, 0), m.I32(laneMask))
				}
				hiShift := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinSub, lane, m.I32(32)), m.I32(31))
				hiMask := m.Select(b, m.Cmp(b, dxil.PredUGEI, lane, m.I32(32)),
					m.Bin(b, dxil.BinSub, m.Bin(b, dxil.BinShl, oneI32, hiShift), oneI32),
					zeroI32)
				hiCnt := sh.UnaryBitsI32(b, 31, m.Bin(b, dxil.BinAnd, aI, hiMask))
				writeV(vdst, m.Bin(b, dxil.BinAdd, hiCnt, bI))
				ok = true
			case op == 0x310: // v_sub_co_u32
				writeV(vdst, m.Bin(b, dxil.BinSub, aI, bI))
				ok = true
			case op == 0x319: // v_subrev_co_u32
				writeV(vdst, m.Bin(b, dxil.BinSub, bI, aI))
				ok = true
			case op == 0x151 || op == 0x351: // v_min3_f32 (GFX10 = 0x151)
				res := sh.BinaryF32(b, 36, sh.BinaryF32(b, 36, aF, bF), cF)
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				writeV(vdst, asI32(res))
				ok = true
			case op == 0x152: // v_min3_i32
				m1 := m.Select(b, m.Cmp(b, dxil.PredSLT, aI, bI), aI, bI)
				writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredSLT, m1, cI), m1, cI))
				ok = true
			case op == 0x153: // v_min3_u32
				m1 := m.Select(b, m.Cmp(b, dxil.PredULTI, aI, bI), aI, bI)
				writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredULTI, m1, cI), m1, cI))
				ok = true
			case op == 0x154 || op == 0x354: // v_max3_f32 (GFX10 = 0x154)
				res := sh.BinaryF32(b, 35, sh.BinaryF32(b, 35, aF, bF), cF)
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				writeV(vdst, asI32(res))
				ok = true
			case op == 0x155: // v_max3_i32
				m1 := m.Select(b, m.Cmp(b, dxil.PredSGT, aI, bI), aI, bI)
				writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredSGT, m1, cI), m1, cI))
				ok = true
			case op == 0x156: // v_max3_u32
				m1 := m.Select(b, m.Cmp(b, dxil.PredUGTI, aI, bI), aI, bI)
				writeV(vdst, m.Select(b, m.Cmp(b, dxil.PredUGTI, m1, cI), m1, cI))
				ok = true
			case op == 0x157 || op == 0x357: // v_med3_f32 (GFX10 = 0x157)
				mn := sh.BinaryF32(b, 36, aF, bF)
				mx := sh.BinaryF32(b, 35, aF, bF)
				res := sh.BinaryF32(b, 35, mn, sh.BinaryF32(b, 36, mx, cF))
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				writeV(vdst, asI32(res))
				ok = true
			case op == 0x364: // v_bcnt_u32_b32 : countbits(a) + b
				writeV(vdst, m.Bin(b, dxil.BinAdd, sh.UnaryBitsI32(b, 31, aI), bI))
				ok = true
			case op == 0x36D: // v_add3_u32
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinAdd, aI, bI), cI))
				ok = true
			case op == 0x36E: // v_lshl_or_b32
				writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinShl, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), cI))
				ok = true
			case op == 0x371: // v_and_or_b32
				writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinAnd, aI, bI), cI))
				ok = true
			case op == 0x372: // v_or3_b32
				writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinOr, aI, bI), cI))
				ok = true
			case op == 0x376: // v_lshl_add_u32
				writeV(vdst, m.Bin(b, dxil.BinAdd, m.Bin(b, dxil.BinShl, aI, m.Bin(b, dxil.BinAnd, bI, m.I32(31))), cI))
				ok = true
			case op == 0x377: // v_add_lshl_u32
				writeV(vdst, m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAdd, aI, bI), m.Bin(b, dxil.BinAnd, cI, m.I32(31))))
				ok = true
			case op == 0x344: // v_perm_b32 (sélection d'octets dans 64 bits aI:bI selon cI)
				res := zeroI32
				for byteIdx := uint32(0); byteIdx < 4; byteIdx++ {
					sel := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, cI, m.I32(byteIdx*8)), m.I32(0xFF))
					// sel 0..3 -> octet dans bI ; sel 4..7 -> octet dans aI ; >=8 -> 0 ou 0xFF
					shLo := m.Bin(b, dxil.BinShl, m.Bin(b, dxil.BinAnd, sel, m.I32(3)), m.I32(3))
					fromB := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, bI, shLo), m.I32(0xFF))
					fromA := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, aI, shLo), m.I32(0xFF))
					pick := m.Select(b, m.Cmp(b, dxil.PredULTI, sel, m.I32(4)), fromB, fromA)
					pick = m.Select(b, m.Cmp(b, dxil.PredEQ, sel, m.I32(0x0C)), zeroI32, pick)
					pick = m.Select(b, m.Cmp(b, dxil.PredEQ, sel, m.I32(0x0D)), m.I32(0xFF), pick)
					res = m.Bin(b, dxil.BinOr, res, m.Bin(b, dxil.BinShl, pick, m.I32(byteIdx*8)))
				}
				writeV(vdst, res)
				ok = true
			case op == 0x342 || op == 0x343: // v_interp_p1ll_f16 / v_interp_p1lv_f16 (étape 1 d'interpolation FP16 PS)
				ok = true
			case op == 0x35A: // v_interp_p2_f16 (étape 2 d'interpolation FP16 PS -> écrit f16 dans vdst)
				if stg == dxil.StagePS {
					attr := src0 & 0x3F
					ch := uint8((src0 >> 6) & 0x3)
					nonPosIdx := uint32(0)
					for sigID, el := range sh.Inputs {
						if el.Kind == 3 {
							continue
						}
						if nonPosIdx == attr {
							if ch < el.Cols {
								valF := sh.LoadInputF32(b, uint32(sigID), zeroI32, ch)
								h16 := f32ToF16(valF)
								if (ins.Word0>>14)&1 != 0 { // op_sel[3] : mot haut [31:16]
									writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinAnd, vReg[vdst], m.I32(0xFFFF)), m.Bin(b, dxil.BinShl, h16, m.I32(16))))
								} else {
									writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinAnd, vReg[vdst], m.I32(0xFFFF0000)), h16))
								}
							}
							break
						}
						nonPosIdx++
					}
				}
				ok = true
			}

		case EncVOP3P:
			op := (ins.Word0 >> 16) & 0x7F
			vdst := ins.Word0 & 0xFF
			negHi := (ins.Word0 >> 8) & 0x7
			opSel := (ins.Word0 >> 11) & 0x7
			opSelHi := ((ins.Word0 >> 14) & 0x1) | (((ins.Word1 >> 27) & 0x3) << 1)
			clamp := ((ins.Word0 >> 15) & 1) != 0
			negLo := (ins.Word1 >> 29) & 0x7
			s0 := ins.Word1 & 0x1FF
			s1 := (ins.Word1 >> 9) & 0x1FF
			s2 := (ins.Word1 >> 18) & 0x1FF
			aI, bI, cI := readSrcI32(s0, ins.Literal), readSrcI32(s1, ins.Literal), readSrcI32(s2, ins.Literal)
			mixOpF32 := func(v dxil.V, bit uint32) dxil.V {
				var f dxil.V
				if (opSelHi>>bit)&1 == 0 {
					f = asF32(v)
				} else {
					hv := v
					if (opSel>>bit)&1 != 0 {
						hv = m.Bin(b, dxil.BinLShr, v, m.I32(16))
					}
					f = f16ToF32(hv)
				}
				return applyF32Mod(f, (negHi>>bit)&1 != 0, (negLo>>bit)&1 != 0)
			}
			pkLaneF32 := func(v dxil.V, bit uint32, hiLane bool) dxil.V {
				useHi := ((opSel >> bit) & 1) != 0
				if hiLane {
					useHi = ((opSelHi >> bit) & 1) != 0
				}
				hv := v
				if useHi {
					hv = m.Bin(b, dxil.BinLShr, v, m.I32(16))
				}
				neg := ((negLo >> bit) & 1) != 0
				if hiLane {
					neg = ((negHi >> bit) & 1) != 0
				}
				return applyF32Mod(f16ToF32(hv), false, neg)
			}
			switch op {
			case 0x20, 0x21, 0x22: // v_fma_mix_f32 / v_fma_mixlo_f16 / v_fma_mixhi_f16
				res := sh.FMA(b, mixOpF32(aI, 0), mixOpF32(bI, 1), mixOpF32(cI, 2))
				if clamp {
					res = sh.UnaryF32(b, 7, res)
				}
				switch op {
				case 0x20:
					writeV(vdst, asI32(res))
				case 0x21:
					lo := f32ToF16(res)
					writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinAnd, vReg[vdst], m.I32(0xFFFF0000)), lo))
				case 0x22:
					hi := m.Bin(b, dxil.BinShl, f32ToF16(res), m.I32(16))
					writeV(vdst, m.Bin(b, dxil.BinOr, m.Bin(b, dxil.BinAnd, vReg[vdst], m.I32(0xFFFF)), hi))
				}
				ok = true
			case 0x0E: // v_pk_fma_f16
				rLo := sh.FMA(b, pkLaneF32(aI, 0, false), pkLaneF32(bI, 1, false), pkLaneF32(cI, 2, false))
				rHi := sh.FMA(b, pkLaneF32(aI, 0, true), pkLaneF32(bI, 1, true), pkLaneF32(cI, 2, true))
				if clamp {
					rLo = sh.UnaryF32(b, 7, rLo)
					rHi = sh.UnaryF32(b, 7, rHi)
				}
				writeV(vdst, m.Bin(b, dxil.BinOr, f32ToF16(rLo), m.Bin(b, dxil.BinShl, f32ToF16(rHi), m.I32(16))))
				ok = true
			case 0x0F: // v_pk_add_f16
				rLo := m.Bin(b, dxil.BinAdd, pkLaneF32(aI, 0, false), pkLaneF32(bI, 1, false))
				rHi := m.Bin(b, dxil.BinAdd, pkLaneF32(aI, 0, true), pkLaneF32(bI, 1, true))
				if clamp {
					rLo = sh.UnaryF32(b, 7, rLo)
					rHi = sh.UnaryF32(b, 7, rHi)
				}
				writeV(vdst, m.Bin(b, dxil.BinOr, f32ToF16(rLo), m.Bin(b, dxil.BinShl, f32ToF16(rHi), m.I32(16))))
				ok = true
			case 0x10: // v_pk_mul_f16
				rLo := m.Bin(b, dxil.BinMul, pkLaneF32(aI, 0, false), pkLaneF32(bI, 1, false))
				rHi := m.Bin(b, dxil.BinMul, pkLaneF32(aI, 0, true), pkLaneF32(bI, 1, true))
				if clamp {
					rLo = sh.UnaryF32(b, 7, rLo)
					rHi = sh.UnaryF32(b, 7, rHi)
				}
				writeV(vdst, m.Bin(b, dxil.BinOr, f32ToF16(rLo), m.Bin(b, dxil.BinShl, f32ToF16(rHi), m.I32(16))))
				ok = true
			case 0x11: // v_pk_min_f16
				rLo := sh.BinaryF32(b, 36, pkLaneF32(aI, 0, false), pkLaneF32(bI, 1, false))
				rHi := sh.BinaryF32(b, 36, pkLaneF32(aI, 0, true), pkLaneF32(bI, 1, true))
				writeV(vdst, m.Bin(b, dxil.BinOr, f32ToF16(rLo), m.Bin(b, dxil.BinShl, f32ToF16(rHi), m.I32(16))))
				ok = true
			case 0x12: // v_pk_max_f16
				rLo := sh.BinaryF32(b, 35, pkLaneF32(aI, 0, false), pkLaneF32(bI, 1, false))
				rHi := sh.BinaryF32(b, 35, pkLaneF32(aI, 0, true), pkLaneF32(bI, 1, true))
				writeV(vdst, m.Bin(b, dxil.BinOr, f32ToF16(rLo), m.Bin(b, dxil.BinShl, f32ToF16(rHi), m.I32(16))))
				ok = true
			}

		case EncSMEM:
			op := (ins.Word0 >> 18) & 0xFF
			sbase := (ins.Word0 & 0x3F) * 2
			sdata := (ins.Word0 >> 6) & 0x7F
			off := ins.Word1 & 0x1FFFFF
			soff := (ins.Word1 >> 25) & 0x7F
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
				isBufferLoad := op >= 0x08 && op <= 0x0C
				if isBufferLoad && sbase < 106 && sDescValid[sbase] {
					// s_buffer_load_dword* sur un descripteur V# chargé depuis le heap bindless :
					// calcule l'index 1:1 dans ResourceDescriptorHeap[] à partir de sReg[sDescBase[sbase]] (SSA-safe).
					slotIdx := calcBindlessSlot(sbase)
					byteOff := m.I32(off)
					if soff < 106 {
						byteOff = m.Bin(b, dxil.BinAdd, byteOff, sReg[soff])
					}
					h := sh.CreateHandleFromHeap(b, slotIdx, false, true, 11, 0)
					var ptVals []dxil.V
					var hasUAVVA dxil.V
					if stg == dxil.StageCS || stg == dxil.StageMS {
						uavLo, uavHi, hv := loadBindlessUAVVA(slotIdx)
						vaLo, vaHi := addVA(uavLo, uavHi, byteOff)
						var isMap dxil.V
						ptVals, isMap = loadFromGuestVA(vaLo, vaHi, count)
						hasUAVVA = m.Bin(b, dxil.BinAnd, hv, isMap)
					}
					for k := uint32(0); k < count && sdata+k < 106; k += 4 {
						rem := count - k
						if rem > 4 {
							rem = 4
						}
						mask := uint8((1 << rem) - 1)
						loaded := sh.RawBufferLoadI32(b, h, m.Bin(b, dxil.BinAdd, byteOff, m.I32(k*4)), mask)
						for j := uint32(0); j < rem && sdata+k+j < 106; j++ {
							if ptVals != nil {
								sReg[sdata+k+j] = m.Select(b, hasUAVVA, ptVals[k+j], loaded[j])
							} else {
								sReg[sdata+k+j] = loaded[j]
							}
							sDescValid[sdata+k+j] = false
						}
					}
					ok = true
					break
				}
				if !foundCBSlot && off%32 == 0 && off < 1024 {
					cbDescSlot = off / 32
					foundCBSlot = true
				}
				// Capture l'index ResourceDescriptorHeap[] AVANT d'écraser sReg[sdata..sdata+count-1]
				// (sdata recouvre fréquemment sbase dans les Pixel Shaders HDR / Tonemap !).
				var savedDescSlot dxil.V
				hasSavedDesc := false
				if !isBufferLoad && (count == 4 || count == 8) && sbase < 106 && sdata < 106 {
					heapOff := m.Bin(b, dxil.BinAdd, sReg[sbase], m.I32(off))
					if soff < 106 {
						heapOff = m.Bin(b, dxil.BinAdd, heapOff, sReg[soff])
					}
					// Soustrait l'adresse de base du heap bindless placé (ud[63] = CB offset 16380) si l'adresse
					// pointe dans le heap principal (0..524287), sinon conserve l'offset relatif des tables dynamiques (524288..929999).
					heapBaseLo := readCB(16380)
					heapRel := m.Bin(b, dxil.BinSub, heapOff, heapBaseLo)
					inPrimary := m.Bin(b, dxil.BinAnd,
						m.Cmp(b, dxil.PredNE, heapBaseLo, zeroI32),
						m.Cmp(b, dxil.PredULTI, heapRel, m.I32(524288*32)))
					effOff := m.Select(b, inPrimary, heapRel, heapOff)
					rawSlot := m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, effOff, m.I32(5)), m.I32(0xFFFFF))
					savedDescSlot = m.Select(b, m.Cmp(b, dxil.PredULTI, rawSlot, m.I32(930000)), rawSlot, m.I32(970000))
					hasSavedDesc = true
				}
				// Charge les valeurs depuis la Table de Pages GPU 2 niveaux (t0, space 2) si s[sbase:sbase+1]
				// contient une adresse virtuelle 64-bit invitée (y compris V# construit en place pour s_buffer_load_dword* :
				// s[sbase]=vaLo, s[sbase+1]&0xFFFF=vaHi !), sinon repli transparent sur le Root CBV b0/b1.
				var ptVals []dxil.V
				var hasPtr dxil.V
				usePT := sbase+1 < 106
				if usePT {
					hiRaw := sReg[sbase+1]
					if isBufferLoad {
						hiRaw = m.Bin(b, dxil.BinAnd, hiRaw, m.I32(0xFFFF))
					}
					vaLo, vaHi := addVA(sReg[sbase], hiRaw, m.I32(off))
					if soff < 106 {
						vaLo, vaHi = addVA(vaLo, vaHi, sReg[soff])
					}
					hasPtr = m.Bin(b, dxil.BinAnd, m.Cmp(b, dxil.PredNE, vaHi, zeroI32), m.Cmp(b, dxil.PredULTI, vaHi, m.I32(0x100)))
					ptVals, _ = loadFromGuestVA(vaLo, vaHi, count)
				}
				if soff < 106 {
					baseOff := m.Bin(b, dxil.BinAdd, sReg[soff], m.I32(off))
					for k := uint32(0); k < count && sdata+k < 106; k++ {
						cbVal := readCBDynamic(m.Bin(b, dxil.BinAdd, baseOff, m.I32(k*4)))
						if usePT {
							sReg[sdata+k] = m.Select(b, hasPtr, ptVals[k], cbVal)
						} else {
							sReg[sdata+k] = cbVal
						}
						sDescValid[sdata+k] = false
					}
				} else {
					for k := uint32(0); k < count && sdata+k < 106; k++ {
						cbVal := readCB(off + k*4)
						if usePT {
							sReg[sdata+k] = m.Select(b, hasPtr, ptVals[k], cbVal)
						} else {
							sReg[sdata+k] = cbVal
						}
						sDescValid[sdata+k] = false
					}
				}
				if hasSavedDesc {
					sDescValid[sdata] = true
					sDescSlot[sdata] = savedDescSlot
				}
				ok = true
			} else if (op >= 0x10 && op <= 0x12) || (op >= 0x18 && op <= 0x1A) {
				// s_store_dword* (0x10..0x12) et s_buffer_store_dword* (0x18..0x1A) -> PagePoolBuf VRAM DEFAULT
				storeWords := uint32(1)
				switch op {
				case 0x11, 0x19:
					storeWords = 2
				case 0x12, 0x1A:
					storeWords = 4
				}
				isBufStore := op >= 0x18
				var vaLo, vaHi dxil.V
				if isBufStore && sbase < 106 && sDescValid[sbase] {
					slotIdx := calcBindlessSlot(sbase)
					uavLo, uavHi, _ := loadBindlessUAVVA(slotIdx)
					vaLo, vaHi = addVA(uavLo, uavHi, m.I32(off))
					if soff < 106 {
						vaLo, vaHi = addVA(vaLo, vaHi, sReg[soff])
					}
				} else if sbase+1 < 106 {
					hiRaw := sReg[sbase+1]
					if isBufStore {
						hiRaw = m.Bin(b, dxil.BinAnd, hiRaw, m.I32(0xFFFF))
					}
					vaLo, vaHi = addVA(sReg[sbase], hiRaw, m.I32(off))
					if soff < 106 {
						vaLo, vaHi = addVA(vaLo, vaHi, sReg[soff])
					}
				} else {
					vaLo, vaHi = zeroI32, zeroI32
				}
				v0, v1, v2, v3 := zeroI32, zeroI32, zeroI32, zeroI32
				if sdata < 106 {
					v0 = sReg[sdata]
				}
				if storeWords >= 2 && sdata+1 < 106 {
					v1 = sReg[sdata+1]
				}
				if storeWords >= 4 && sdata+2 < 106 {
					v2 = sReg[sdata+2]
				}
				if storeWords >= 4 && sdata+3 < 106 {
					v3 = sReg[sdata+3]
				}
				storeToGuestVA(vaLo, vaHi, v0, v1, v2, v3, uint8((1<<storeWords)-1))
				ok = true
			} else if (op >= 0x40 && op <= 0x4B) || (op >= 0x80 && op <= 0x8B) {
				// s_buffer_atomic_* (0x40..0x4B) et s_atomic_* (0x80..0x8B) : atomique scalaire 1×/Wave !
				isBufAtomic := op < 0x80
				subOp := op & 0x0F
				var vaLo, vaHi dxil.V
				if isBufAtomic && sbase < 106 && sDescValid[sbase] {
					slotIdx := calcBindlessSlot(sbase)
					uavLo, uavHi, _ := loadBindlessUAVVA(slotIdx)
					vaLo, vaHi = addVA(uavLo, uavHi, m.I32(off))
					if soff < 106 {
						vaLo, vaHi = addVA(vaLo, vaHi, sReg[soff])
					}
				} else if sbase+1 < 106 {
					hiRaw := sReg[sbase+1]
					if isBufAtomic {
						hiRaw = m.Bin(b, dxil.BinAnd, hiRaw, m.I32(0xFFFF))
					}
					vaLo, vaHi = addVA(sReg[sbase], hiRaw, m.I32(off))
					if soff < 106 {
						vaLo, vaHi = addVA(vaLo, vaHi, sReg[soff])
					}
				} else {
					vaLo, vaHi = zeroI32, zeroI32
				}
				// Seule la lane 0 applique l'effet (sans branchement pour add/sub/or/xor/and/inc) ; WaveReadLaneAt(old, 0) diffuse l'ancien résultat.
				lane0 := m.Cmp(b, dxil.PredEQ, sh.WaveGetLaneIndex(b), zeroI32)
				sVal := zeroI32
				sCmp := zeroI32
				if sdata < 106 {
					sVal = sReg[sdata]
				}
				if sdata+1 < 106 {
					sCmp = sReg[sdata+1]
				}
				gfxAtomicOp := uint32(0x32) // add par défaut
				effVal := sVal
				switch subOp {
				case 0x00: // swap
					gfxAtomicOp = 0x30
				case 0x01: // cmpswap
					gfxAtomicOp = 0x31
				case 0x02: // add
					gfxAtomicOp = 0x32
					effVal = m.Select(b, lane0, sVal, zeroI32)
				case 0x03: // sub
					gfxAtomicOp = 0x33
					effVal = m.Select(b, lane0, sVal, zeroI32)
				case 0x04: // smin
					gfxAtomicOp = 0x35
				case 0x05: // umin
					gfxAtomicOp = 0x36
				case 0x06: // smax
					gfxAtomicOp = 0x37
				case 0x07: // umax
					gfxAtomicOp = 0x38
				case 0x08: // and
					gfxAtomicOp = 0x39
					effVal = m.Select(b, lane0, sVal, allOnes)
				case 0x09: // or
					gfxAtomicOp = 0x3A
					effVal = m.Select(b, lane0, sVal, zeroI32)
				case 0x0A: // xor
					gfxAtomicOp = 0x3B
					effVal = m.Select(b, lane0, sVal, zeroI32)
				case 0x0B: // inc
					gfxAtomicOp = 0x32
					effVal = m.Select(b, lane0, oneI32, zeroI32)
				}
				old := atomicGuestVA(vaLo, vaHi, effVal, sCmp, gfxAtomicOp)
				if (ins.Word0>>16)&1 != 0 && sdata < 106 { // glc = return old value
					sReg[sdata] = sh.WaveReadLaneAt(b, old, zeroI32)
					sDescValid[sdata] = false
				}
				ok = true
			}

		case EncMUBUF, EncMTBUF:
			op := (ins.Word0 >> 18) & 0x7F
			if ins.Encoding == EncMTBUF {
				op = (ins.Word0 >> 16) & 0x7
			}
			immOff := ins.Word0 & 0xFFF
			offen := (ins.Word0>>12)&1 != 0
			idxen := (ins.Word0>>13)&1 != 0
			vaddr := ins.Word1 & 0xFF
			vdata := (ins.Word1 >> 8) & 0xFF
			srsrc := (ins.Word1 >> 16) & 0x1F
			soff := (ins.Word1 >> 24) & 0xFF
			offVal := m.I32(immOff)
			if offen {
				offVal = m.Bin(b, dxil.BinAdd, offVal, vReg[vaddr])
			} else if idxen {
				// Mode idxen (fetch de sommet/enregistrement indexé) : stride par défaut 16 octets
				offVal = m.Bin(b, dxil.BinAdd, offVal, m.Bin(b, dxil.BinShl, vReg[vaddr], m.I32(4)))
			}
			if soff < 106 {
				offVal = m.Bin(b, dxil.BinAdd, offVal, sReg[soff])
			}
			heapIdx := m.I32(srsrc)
			nonUni := false
			if baseS := srsrc * 4; baseS < 106 && sDescValid[baseS] {
				heapIdx = calcBindlessSlot(baseS)
				nonUni = true
			}
			isStore := ins.Encoding == EncMUBUF && (op >= 0x18 && op <= 0x1F)
			isAtomic := ins.Encoding == EncMUBUF && (op >= 0x30 && op <= 0x3B)
			if isAtomic {
				glc := ((ins.Word0 >> 14) & 1) != 0
				var old dxil.V
				if baseS := srsrc * 4; baseS+1 < 106 && !sDescValid[baseS] {
					hiRaw := m.Bin(b, dxil.BinAnd, sReg[baseS+1], m.I32(0xFFFF))
					vaLo, vaHi := addVA(sReg[baseS], hiRaw, offVal)
					old = atomicGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], op)
				} else {
					uavLo, uavHi, _ := loadBindlessUAVVA(heapIdx)
					vaLo, vaHi := addVA(uavLo, uavHi, offVal)
					old = atomicGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], op)
				}
				if glc {
					writeV(vdata, old)
				}
				ok = true
			} else if isStore {
				n := uint32(1)
				if op == 0x1D {
					n = 2
				} else if op == 0x1E {
					n = 3
				} else if op == 0x1F {
					n = 4
				}
				mask := uint8((1 << n) - 1)
				if baseS := srsrc * 4; baseS+1 < 106 && !sDescValid[baseS] {
					hiRaw := m.Bin(b, dxil.BinAnd, sReg[baseS+1], m.I32(0xFFFF))
					vaLo, vaHi := addVA(sReg[baseS], hiRaw, offVal)
					storeToGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], vReg[(vdata+2)&0xFF], vReg[(vdata+3)&0xFF], mask)
				} else {
					uavLo, uavHi, _ := loadBindlessUAVVA(heapIdx)
					vaLo, vaHi := addVA(uavLo, uavHi, offVal)
					storeToGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], vReg[(vdata+2)&0xFF], vReg[(vdata+3)&0xFF], mask)
				}
				ok = true
			} else {
				n := uint32(1)
				switch op {
				case 0x01, 0x0D, 0x15:
					n = 2
				case 0x02, 0x0E, 0x16:
					n = 3
				case 0x03, 0x0F, 0x17:
					n = 4
				}
				// MTBUF (tbuffer_load_format_*) : décompression matérielle des formats sommets GFX10
				// (8_8_8_8_UNORM, 16_16_16_16_UNORM/SNORM/FLOAT, 10_10_10_2_UNORM, 11_11_10_FLOAT, etc.).
				var mtBits []uint32
				var mtNum uint8
				if ins.Encoding == EncMTBUF {
					mtFmt := (ins.Word0 >> 19) & 0x7F
					mtBits, mtNum = gfx10BufferFormat(mtFmt)
				}
				loadWords := n
				var subByteOff dxil.V
				subDword := false
				if len(mtBits) > 0 {
					totalBits := uint32(0)
					for _, bw := range mtBits {
						totalBits += bw
					}
					if totalBits < 32 {
						loadWords = 1
						subDword = true
						subByteOff = m.Bin(b, dxil.BinAnd, offVal, m.I32(3))
						offVal = m.Bin(b, dxil.BinAnd, offVal, m.I32(0xFFFFFFFC))
					} else {
						loadWords = totalBits / 32
						if loadWords > 4 {
							loadWords = 4
						}
					}
				}
				h := sh.CreateHandleFromHeap(b, heapIdx, false, nonUni, 11, 0)
				loaded := sh.RawBufferLoadI32(b, h, offVal, uint8((1<<loadWords)-1))
				var rawWords [4]dxil.V
				if baseS := srsrc * 4; baseS+1 < 106 && !sDescValid[baseS] {
					// V# construit en place dans s[baseS:baseS+3] (Root SRV/CBV 64-bit : vaLo=s[baseS], vaHi=s[baseS+1]&0xFFFF)
					hiRaw := m.Bin(b, dxil.BinAnd, sReg[baseS+1], m.I32(0xFFFF))
					vaLo, vaHi := addVA(sReg[baseS], hiRaw, offVal)
					hasPtr := m.Bin(b, dxil.BinAnd, m.Cmp(b, dxil.PredNE, vaHi, zeroI32), m.Cmp(b, dxil.PredULTI, vaHi, m.I32(0x100)))
					ptVals, isMap := loadFromGuestVA(vaLo, vaHi, loadWords)
					usePT := m.Bin(b, dxil.BinAnd, hasPtr, isMap)
					for k := uint32(0); k < loadWords; k++ {
						rawWords[k] = m.Select(b, usePT, ptVals[k], loaded[k])
					}
				} else if stg == dxil.StageCS || stg == dxil.StageMS {
					uavLo, uavHi, hasUAVVA := loadBindlessUAVVA(heapIdx)
					vaLo, vaHi := addVA(uavLo, uavHi, offVal)
					ptVals, isMap := loadFromGuestVA(vaLo, vaHi, loadWords)
					usePT := m.Bin(b, dxil.BinAnd, hasUAVVA, isMap)
					for k := uint32(0); k < loadWords; k++ {
						rawWords[k] = m.Select(b, usePT, ptVals[k], loaded[k])
					}
				} else {
					for k := uint32(0); k < loadWords; k++ {
						rawWords[k] = loaded[k]
					}
				}
				if subDword {
					shBits := m.Bin(b, dxil.BinShl, subByteOff, m.I32(3))
					rawWords[0] = m.Bin(b, dxil.BinLShr, rawWords[0], shBits)
				}
				if len(mtBits) > 0 {
					// Dépaquetage exact canal par canal selon UfmtGFX10 (0=Unorm, 1=Snorm, 2=Uscaled, 3=Sscaled, 4=Uint, 5=Sint, 6=Float)
					bitPos := uint32(0)
					for k := uint32(0); k < n; k++ {
						var val dxil.V
						if int(k) < len(mtBits) {
							bw := mtBits[k]
							word := rawWords[bitPos/32]
							field := word
							if bw < 32 {
								field = m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, word, m.I32(bitPos%32)), m.I32((1<<bw)-1))
							}
							bitPos += bw
							signExt := func() dxil.V {
								if bw == 32 {
									return field
								}
								shAmt := m.I32(32 - bw)
								return m.Bin(b, dxil.BinAShr, m.Bin(b, dxil.BinShl, field, shAmt), shAmt)
							}
							switch mtNum {
							case 0: // Unorm
								f := m.Cast(b, dxil.CastUiToFp, field, sh.T.F32)
								invMax := float32(1.0 / float64((uint64(1)<<bw)-1))
								val = asI32(m.Bin(b, dxil.BinMul, f, m.F32(invMax)))
							case 1: // Snorm
								s := signExt()
								f := m.Cast(b, dxil.CastSiToFp, s, sh.T.F32)
								invMax := float32(1.0 / float64((uint64(1)<<(bw-1))-1))
								q := m.Bin(b, dxil.BinMul, f, m.F32(invMax))
								negOne := m.F32(-1.0)
								q = m.Select(b, m.Cmp(b, dxil.PredOLT, q, negOne), negOne, q)
								q = m.Select(b, m.Cmp(b, dxil.PredOGT, q, oneF32), oneF32, q)
								val = asI32(q)
							case 2: // Uscaled
								val = asI32(m.Cast(b, dxil.CastUiToFp, field, sh.T.F32))
							case 3: // Sscaled
								val = asI32(m.Cast(b, dxil.CastSiToFp, signExt(), sh.T.F32))
							case 4: // Uint
								val = field
							case 5: // Sint
								val = signExt()
							case 6: // Float (32-bit, 16-bit half, 11-bit, 10-bit)
								if bw == 32 {
									val = field
								} else {
									h16 := field
									if bw < 16 {
										h16 = m.Bin(b, dxil.BinShl, field, m.I32(15-bw))
									}
									val = asI32(sh.LegacyF16ToF32(b, h16))
								}
							}
						} else if k == 3 {
							if mtNum == 4 || mtNum == 5 {
								val = oneI32
							} else {
								val = asI32(oneF32)
							}
						} else {
							val = zeroI32
						}
						writeV((vdata+k)&0xFF, val)
					}
				} else {
					for k := uint32(0); k < n; k++ {
						writeV((vdata+k)&0xFF, rawWords[k])
					}
				}
				ok = true
			}

		case EncDS:
			op := (ins.Word0 >> 18) & 0xFF
			off0 := ins.Word0 & 0xFF
			off1 := (ins.Word0 >> 8) & 0xFF
			vaddr := ins.Word1 & 0xFF
			data0 := (ins.Word1 >> 8) & 0xFF
			data1 := (ins.Word1 >> 16) & 0xFF
			vdst := (ins.Word1 >> 24) & 0xFF
			baseAddr := m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(off0))
			switch op {
			case 0x00, 0x20: // ds_add_u32 / ds_add_rtn_u32
				old := m.AtomicRmw(b, dxil.RmwAdd, getLDSPtr(baseAddr), vReg[data0])
				if op == 0x20 {
					writeV(vdst, old)
				}
				ok = true
			case 0x01, 0x21: // ds_sub_u32 / ds_sub_rtn_u32
				old := m.AtomicRmw(b, dxil.RmwSub, getLDSPtr(baseAddr), vReg[data0])
				if op == 0x21 {
					writeV(vdst, old)
				}
				ok = true
			case 0x09, 0x29: // ds_and_b32 / ds_and_rtn_b32
				old := m.AtomicRmw(b, dxil.RmwAnd, getLDSPtr(baseAddr), vReg[data0])
				if op == 0x29 {
					writeV(vdst, old)
				}
				ok = true
			case 0x0A, 0x2A: // ds_or_b32 / ds_or_rtn_b32
				old := m.AtomicRmw(b, dxil.RmwOr, getLDSPtr(baseAddr), vReg[data0])
				if op == 0x2A {
					writeV(vdst, old)
				}
				ok = true
			case 0x0D: // ds_write_b32
				m.Store(b, getLDSPtr(baseAddr), vReg[data0])
				ok = true
			case 0x0E: // ds_write2_b32
				m.Store(b, getLDSPtr(m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(off0*4))), vReg[data0])
				m.Store(b, getLDSPtr(m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(off1*4))), vReg[data1])
				ok = true
			case 0x35: // ds_swizzle_b32 (dérivées ddx/ddy quad-swizzle PS : repli sur vReg[vaddr] pour éviter ddx=val-0)
				writeV(vdst, vReg[vaddr])
				ok = true
			case 0x36: // ds_read_b32
				writeV(vdst, m.Load(b, getLDSPtr(baseAddr)))
				ok = true
			case 0x37: // ds_read2_b32
				writeV(vdst, m.Load(b, getLDSPtr(m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(off0*4)))))
				writeV((vdst+1)&0xFF, m.Load(b, getLDSPtr(m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(off1*4)))))
				ok = true
			case 0x4D: // ds_write_b64
				m.Store(b, getLDSPtr(baseAddr), vReg[data0])
				m.Store(b, getLDSPtr(m.Bin(b, dxil.BinAdd, baseAddr, m.I32(4))), vReg[(data0+1)&0xFF])
				ok = true
			case 0x76: // ds_read_b64
				writeV(vdst, m.Load(b, getLDSPtr(baseAddr)))
				writeV((vdst+1)&0xFF, m.Load(b, getLDSPtr(m.Bin(b, dxil.BinAdd, baseAddr, m.I32(4)))))
				ok = true
			}

		case EncVINTRP:
			vdst := (ins.Word0 >> 18) & 0xFF
			attr := (ins.Word0 >> 10) & 0x3F
			ch := uint8((ins.Word0 >> 8) & 0x3)
			if stg == dxil.StagePS {
				// En RDNA2, VINTRP attr=0 désigne le premier attribut interpolé (hors SV_Position / Kind==3).
				nonPosIdx := uint32(0)
				for sigID, el := range sh.Inputs {
					if el.Kind == 3 {
						continue
					}
					if nonPosIdx == attr {
						if ch < el.Cols {
							if el.Comp != 9 {
								writeV(vdst, sh.LoadInputI32(b, uint32(sigID), zeroI32, ch))
							} else {
								writeV(vdst, asI32(sh.LoadInputF32(b, uint32(sigID), zeroI32, ch)))
							}
						}
						break
					}
					nonPosIdx++
				}
			}
			ok = true

		case EncMIMG:
			op := (ins.Word0 >> 18) & 0xFF
			dmask := (ins.Word0 >> 8) & 0xF
			vaddr := ins.Word1 & 0xFF
			vdata := (ins.Word1 >> 8) & 0xFF
			srsrc := (ins.Word1 >> 16) & 0x1F
			mimgAddrReg := func(k uint32) uint32 {
				if k == 0 {
					return vaddr
				}
				if ins.NSACount > 0 {
					idx := k - 1
					w := idx / 4
					if w < uint32(ins.NSACount) {
						return (ins.NSA[w] >> ((idx % 4) * 8)) & 0xFF
					}
				}
				return (vaddr + k) & 0xFF
			}
			// Décalage exact des arguments préfixes GFX10 avant (u, v) pour image_sample* (0x20..0x3F) :
			// bit4 (_o)=+1, bit3 (_c)=+1, low3==2/3 (_d)=+4, low3==5/6 (_b)=+1, 0x27 (_lz)=+0.
			coordOff := uint32(0)
			if op >= 0x20 && op <= 0x3F {
				if (op & 0x10) != 0 {
					coordOff++
				}
				if (op & 0x08) != 0 {
					coordOff++
				}
				low3 := op & 0x07
				if low3 == 2 || low3 == 3 {
					coordOff += 4
				} else if low3 == 5 || low3 == 6 {
					coordOff++
				}
			}
			coordX := vReg[mimgAddrReg(coordOff)]
			coordY := vReg[mimgAddrReg(coordOff+1)]
			u := asF32(coordX)
			v := asF32(coordY)
			if op >= 0x08 && op <= 0x0F { // image_store
				uavIdx := m.I32(srsrc)
				nonUni := false
				if baseS := srsrc * 4; baseS < 106 && sDescValid[baseS] {
					uavIdx = calcBindlessSlot(baseS)
					nonUni = true
				}
				uavH := sh.CreateHandleFromHeap(b, uavIdx, false, nonUni, 2|0x1000, 9)
				sh.TextureStoreF32(b, uavH, coordX, coordY,
					asF32(vReg[vdata]), asF32(vReg[(vdata+1)&0xFF]), asF32(vReg[(vdata+2)&0xFF]), asF32(vReg[(vdata+3)&0xFF]), uint8(dmask))
				ok = true
			} else {
				// Compute Shaders et Pixel Shaders lisent leurs textures/G-Buffers directement dans
				// ResourceDescriptorHeap[] dès que le descripteur T# provient d'une table Bindless (sDescValid),
				// et conservent t0..t3 + s0 en repli statique (UI/artworks/blit sans sDescValid).
				var texH, smpH dxil.V
				baseS := srsrc * 4
				useBindless := stg == dxil.StageCS || (baseS < 106 && sDescValid[baseS])
				if useBindless {
					texIdx := m.I32(srsrc)
					nonUni := false
					if baseS < 106 && sDescValid[baseS] {
						texIdx = calcBindlessSlot(baseS)
						nonUni = true
					}
					if !hasBindlessSmp {
						bindlessSmp = sh.CreateHandleFromHeap(sh.Entry, zeroI32, true, false, 14, 0)
						hasBindlessSmp = true
					}
					texH = sh.CreateHandleFromHeap(b, texIdx, false, nonUni, 2, 9)
					smpH = bindlessSmp
				} else {
					texH, smpH = getTexAndSampler(srsrc)
				}
				var sampled [4]dxil.V
				if op == 0x00 || op == 0x01 { // image_load
					sampled = sh.TextureLoadF32(b, texH, zeroI32, coordX, coordY)
				} else if op == 0x24 || op == 0x25 { // image_sample_l / _lz
					sampled = sh.SampleLevelF32(b, texH, smpH, u, v, zeroF32)
				} else {
					sampled = sh.SampleF32(b, texH, smpH, u, v)
				}
				dstIdx := vdata
				for c := 0; c < 4; c++ {
					if (dmask>>c)&1 != 0 && dstIdx < 256 {
						writeV(dstIdx, asI32(sampled[c]))
						dstIdx++
					}
				}
				ok = true
			}

		case EncFLAT:
			seg := (ins.Word0 >> 14) & 0x3 // 0=flat, 1=scratch, 2=global
			op := (ins.Word0 >> 18) & 0x7F
			immOff := ins.Word0 & 0xFFF
			vaddr := ins.Word1 & 0xFF
			vdata := (ins.Word1 >> 8) & 0xFF
			saddr := (ins.Word1 >> 16) & 0x7F
			vdst := (ins.Word1 >> 24) & 0xFF
			offVal := m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(immOff))
			if saddr < 106 {
				offVal = m.Bin(b, dxil.BinAdd, offVal, sReg[saddr])
			}
			isStore := op >= 0x18 && op <= 0x1F
			isAtomic := op >= 0x30 && op <= 0x3B
			n := uint32(1)
			switch op {
			case 0x0D, 0x1D:
				n = 2
			case 0x0E, 0x1E:
				n = 4
			case 0x0F, 0x1F:
				n = 3
			}
			if isAtomic && seg != 1 {
				glc := ((ins.Word0 >> 16) & 1) != 0
				var old dxil.V
				if saddr < 106 && sDescValid[saddr] {
					heapIdx := calcBindlessSlot(saddr)
					uavLo, uavHi, _ := loadBindlessUAVVA(heapIdx)
					vaLo, vaHi := addVA(uavLo, uavHi, offVal)
					old = atomicGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], op)
				} else {
					var vaLo, vaHi dxil.V
					if saddr < 106 && saddr+1 < 106 {
						delta := m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(immOff))
						vaLo, vaHi = addVA(sReg[saddr], sReg[saddr+1], delta)
					} else {
						vaLo, vaHi = addVA(vReg[vaddr], vReg[(vaddr+1)&0xFF], m.I32(immOff))
					}
					old = atomicGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], op)
				}
				if glc {
					writeV(vdst, old)
				}
				ok = true
			} else if seg == 1 { // scratch_load / scratch_store -> LDS/scratch local
				if isStore {
					for k := uint32(0); k < n; k++ {
						m.Store(b, getLDSPtr(m.Bin(b, dxil.BinAdd, offVal, m.I32(k*4))), vReg[(vdata+k)&0xFF])
					}
				} else {
					for k := uint32(0); k < n; k++ {
						writeV((vdst+k)&0xFF, m.Load(b, getLDSPtr(m.Bin(b, dxil.BinAdd, offVal, m.I32(k*4)))))
					}
				}
				ok = true
			} else if saddr < 106 && sDescValid[saddr] {
				heapIdx := calcBindlessSlot(saddr)
				if isStore {
					uavLo, uavHi, _ := loadBindlessUAVVA(heapIdx)
					vaLo, vaHi := addVA(uavLo, uavHi, offVal)
					storeToGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], vReg[(vdata+2)&0xFF], vReg[(vdata+3)&0xFF], uint8((1<<n)-1))
				} else {
					h := sh.CreateHandleFromHeap(b, heapIdx, false, true, 11, 0)
					loaded := sh.RawBufferLoadI32(b, h, offVal, uint8((1<<n)-1))
					if stg == dxil.StageCS || stg == dxil.StageMS {
						uavLo, uavHi, hasUAVVA := loadBindlessUAVVA(heapIdx)
						vaLo, vaHi := addVA(uavLo, uavHi, offVal)
						ptVals, isMap := loadFromGuestVA(vaLo, vaHi, n)
						usePT := m.Bin(b, dxil.BinAnd, hasUAVVA, isMap)
						for k := uint32(0); k < n; k++ {
							writeV((vdst+k)&0xFF, m.Select(b, usePT, ptVals[k], loaded[k]))
						}
					} else {
						for k := uint32(0); k < n; k++ {
							writeV((vdst+k)&0xFF, loaded[k])
						}
					}
				}
				ok = true
			} else if !isStore {
				// global_load_dword* / flat_load_dword* : traduit l'adresse 64-bit (SGPR pair + vaddr ou VGPR pair)
				// via la Table de Pages GPU 2 niveaux (t0, space 2), avec repli CBV si vaHi == 0.
				var vaLo, vaHi dxil.V
				if saddr < 106 && saddr+1 < 106 {
					delta := m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(immOff))
					vaLo, vaHi = addVA(sReg[saddr], sReg[saddr+1], delta)
				} else {
					vaLo, vaHi = addVA(vReg[vaddr], vReg[(vaddr+1)&0xFF], m.I32(immOff))
				}
				hasPtr := m.Bin(b, dxil.BinAnd, m.Cmp(b, dxil.PredNE, vaHi, zeroI32), m.Cmp(b, dxil.PredULTI, vaHi, m.I32(0x100)))
				ptVals, _ := loadFromGuestVA(vaLo, vaHi, n)
				for k := uint32(0); k < n; k++ {
					cbVal := readCBDynamic(m.Bin(b, dxil.BinAdd, offVal, m.I32(k*4)))
					writeV((vdst+k)&0xFF, m.Select(b, hasPtr, ptVals[k], cbVal))
				}
				ok = true
			} else {
				// global_store_dword* / flat_store_dword* -> écrit dans le PagePoolBuf VRAM DEFAULT persistant !
				var vaLo, vaHi dxil.V
				if saddr < 106 && saddr+1 < 106 {
					delta := m.Bin(b, dxil.BinAdd, vReg[vaddr], m.I32(immOff))
					vaLo, vaHi = addVA(sReg[saddr], sReg[saddr+1], delta)
				} else {
					vaLo, vaHi = addVA(vReg[vaddr], vReg[(vaddr+1)&0xFF], m.I32(immOff))
				}
				storeToGuestVA(vaLo, vaHi, vReg[vdata], vReg[(vdata+1)&0xFF], vReg[(vdata+2)&0xFF], vReg[(vdata+3)&0xFF], uint8((1<<n)-1))
				ok = true
			}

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
						val := asF32(vReg[vsrc[c]])
						if execStaticTrue {
							expPos[c] = val
						} else {
							expPos[c] = m.Select(b, execMask, val, expPos[c])
						}
					}
				}
			case target >= 32 && target < 40: // param0..7
				p := target - 32
				for c := 0; c < 4; c++ {
					if (en>>c)&1 != 0 {
						val := asF32(vReg[vsrc[c]])
						if execStaticTrue {
							expParam[p][c] = val
						} else {
							expParam[p][c] = m.Select(b, execMask, val, expParam[p][c])
						}
					}
				}
			case target == 20 && stg == dxil.StageMS: // exp prim (NGG/Mesh : 3 indices 9-bit dans vsrc[0], bit 31 = cull)
				packed := vReg[vsrc[0]]
				culled := m.Cmp(b, dxil.PredSLT, packed, zeroI32)
				if !execStaticTrue {
					culled = m.Bin(b, dxil.BinOr, culled, m.Bin(b, dxil.BinXor, execMask, trueB))
				}
				idxMask := uint32(127)
				if sh.Mesh != nil && sh.Mesh.MaxVertices > 128 {
					idxMask = 255
				}
				i0 := m.Select(b, culled, zeroI32, m.Bin(b, dxil.BinAnd, packed, m.I32(idxMask)))
				i1 := m.Select(b, culled, zeroI32, m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, packed, m.I32(10)), m.I32(idxMask)))
				i2 := m.Select(b, culled, zeroI32, m.Bin(b, dxil.BinAnd, m.Bin(b, dxil.BinLShr, packed, m.I32(20)), m.I32(idxMask)))
				sh.EmitIndices(b, meshTid, i0, i1, i2)
			case target < 4: // mrt0..3
				compr := ((ins.Word0 >> 10) & 1) != 0
				if compr {
					// Mode RDNA2 compressé FP16 (compr=1) : vsrc[0] = {R_f16, G_f16}, vsrc[1] = {B_f16, A_f16} !
					// Sans décompression, les 2xFP16 packés (ex: 0x38003800 = 0.5,0.5) étaient réinterprétés en float32 = 3e-5 (noir) !
					if (en & 0x3) != 0 {
						p0 := vReg[vsrc[0]]
						rVal := f16ToF32(p0)
						gVal := f16ToF32(m.Bin(b, dxil.BinLShr, p0, m.I32(16)))
						if execStaticTrue {
							expMRT[target][0] = rVal
							expMRT[target][1] = gVal
						} else {
							expMRT[target][0] = m.Select(b, execMask, rVal, expMRT[target][0])
							expMRT[target][1] = m.Select(b, execMask, gVal, expMRT[target][1])
						}
					}
					if (en & 0xC) != 0 {
						p1 := vReg[vsrc[1]]
						bVal := f16ToF32(p1)
						aVal := f16ToF32(m.Bin(b, dxil.BinLShr, p1, m.I32(16)))
						if execStaticTrue {
							expMRT[target][2] = bVal
							expMRT[target][3] = aVal
						} else {
							expMRT[target][2] = m.Select(b, execMask, bVal, expMRT[target][2])
							expMRT[target][3] = m.Select(b, execMask, aVal, expMRT[target][3])
						}
					}
				} else {
					for c := 0; c < 4; c++ {
						if (en>>c)&1 != 0 {
							val := asF32(vReg[vsrc[c]])
							if execStaticTrue {
								expMRT[target][c] = val
							} else {
								expMRT[target][c] = m.Select(b, execMask, val, expMRT[target][c])
							}
						}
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

	// Construction du graphe de flot de contrôle (CFG) RDNA2 -> blocs de base DXIL + nœuds SSA Phi
	cfgBlocks := buildDXILCFG(insts)
	multiBlock := len(cfgBlocks) > 1
	if !multiBlock {
		// Chemin rapide mono-bloc (0 overhead sur shaders linéaires)
		for _, ins := range insts {
			if ins.Encoding == EncSOPP && ((ins.Word0>>16)&0x7F) == 0x01 {
				lowered++
				break
			}
			emitOneInst(ins)
		}
	} else {
		// Multi-bloc CFG complet : vraies branches conditionnelles (s_cbranch_*) et boucles avec nœuds Phi SSA
		dirty := analyzeDirtyRegs(insts, cfgBlocks)
		if dirty.exec {
			execStaticTrue = false
		}

		// Snapshot de l'état initial (entrée du shader, qui domine tous les blocs)
		loopIter := zeroI32
		const maxLoopBackEdges uint32 = 512
		snapState := func() dxilRegState {
			var st dxilRegState
			copy(st.s[:], sReg)
			copy(st.descSlot[:], sDescSlot[:])
			copy(st.descValid[:], sDescValid[:])
			copy(st.v[:], vReg)
			st.scc, st.vcc, st.exec = scc, vcc, execMask
			st.loopIter = loopIter
			st.expPos = expPos
			st.expParam = expParam
			st.expMRT = expMRT
			return st
		}
		loadState := func(st dxilRegState) {
			copy(sReg, st.s[:])
			copy(sDescSlot[:], st.descSlot[:])
			copy(sDescValid[:], st.descValid[:])
			copy(vReg, st.v[:])
			scc, vcc, execMask = st.scc, st.vcc, st.exec
			loopIter = st.loopIter
			expPos = st.expPos
			expParam = st.expParam
			expMRT = st.expMRT
		}
		entryState := snapState()

		// Alloue les blocs DXIL atteignables. Si le bloc 0 a un prédécesseur (boucle vers PC=0),
		// on conserve sh.Entry comme pré-en-tête et on crée un bloc séparé pour cfgBlocks[0].
		entryHasPred := len(cfgBlocks[0].preds) > 0
		for i := range cfgBlocks {
			if !cfgBlocks[i].reachable {
				continue
			}
			if i == 0 && !entryHasPred {
				cfgBlocks[i].dxBlock = sh.Entry
			} else {
				cfgBlocks[i].dxBlock = m.NewBlock()
			}
		}
		if entryHasPred {
			m.Terminate(sh.Entry, dxil.Term{Kind: dxil.TermBr, True: cfgBlocks[0].dxBlock})
		}
		exitBlock := m.NewBlock()

		// Pré-crée les nœuds Phi pour tout bloc atteignable ayant >1 prédécesseur ou une arête arrière
		blkPhis := make([]*dxilBlockPhis, len(cfgBlocks))
		for i := range cfgBlocks {
			cb := &cfgBlocks[i]
			if !cb.reachable {
				continue
			}
			needPhi := false
			if i == 0 {
				needPhi = entryHasPred
			} else if len(cb.preds) > 1 || (len(cb.preds) == 1 && cb.preds[0] >= i) {
				needPhi = true
			}
			if needPhi {
				blkPhis[i] = allocBlockPhis(m, sh.T.I32, sh.T.I1, sh.T.F32, cb.dxBlock, dirty)
			}
		}

		exitStates := make([]dxilRegState, len(cfgBlocks))
		var exitPreds []int

		for i := range cfgBlocks {
			cb := &cfgBlocks[i]
			if !cb.reachable {
				continue
			}
			b = cb.dxBlock
			if blkPhis[i] != nil {
				loadState(overlayPhis(entryState, blkPhis[i]))
			} else if i == 0 {
				loadState(entryState)
			} else if len(cb.preds) == 1 {
				loadState(exitStates[cb.preds[0]])
			} else {
				loadState(entryState)
			}

			// Émet toutes les instructions du bloc sauf le terminateur SOPP final
			endEmit := cb.end
			if cb.termOp != 0 {
				endEmit = cb.end - 1
			}
			for idx := cb.start; idx < endEmit; idx++ {
				emitOneInst(insts[idx])
			}
			if cb.termOp != 0 {
				lowered++
			}
			// Garde anti-TDR GPU sur toute arête arrière (boucle) : garantit une terminaison bornée (< 512 itérations)
			isBackTarget := cb.targetBlk >= 0 && cb.targetBlk <= i
			var canLoop dxil.V
			if isBackTarget && dirty.hasBackEdge {
				loopIter = m.Bin(b, dxil.BinAdd, loopIter, oneI32)
				canLoop = m.Cmp(b, dxil.PredULTI, loopIter, m.I32(maxLoopBackEdges))
			}
			exitStates[i] = snapState()

			// Termine le bloc DXIL selon son terminateur RDNA2
			resolveDX := func(blkIdx int) int {
				if blkIdx < 0 || blkIdx >= len(cfgBlocks) || !cfgBlocks[blkIdx].reachable {
					return exitBlock
				}
				return cfgBlocks[blkIdx].dxBlock
			}
			emitCondBranch := func(cond dxil.V, trueBlk, falseBlk int) {
				t, f := resolveDX(trueBlk), resolveDX(falseBlk)
				c := cond
				if isBackTarget && dirty.hasBackEdge {
					if trueBlk == cb.targetBlk {
						c = m.Bin(b, dxil.BinAnd, c, canLoop)
					} else if falseBlk == cb.targetBlk {
						c = m.Bin(b, dxil.BinOr, c, m.Bin(b, dxil.BinXor, canLoop, trueB))
					}
				}
				m.Terminate(b, dxil.Term{Kind: dxil.TermCondBr, Cond: c, True: t, False: f})
				if t == exitBlock || f == exitBlock {
					exitPreds = append(exitPreds, i)
				}
			}
			switch cb.termOp {
			case 0x01: // s_endpgm
				m.Terminate(b, dxil.Term{Kind: dxil.TermBr, True: exitBlock})
				exitPreds = append(exitPreds, i)
			case 0x02: // s_branch
				t := resolveDX(cb.targetBlk)
				if isBackTarget && dirty.hasBackEdge && t != exitBlock {
					m.Terminate(b, dxil.Term{Kind: dxil.TermCondBr, Cond: canLoop, True: t, False: exitBlock})
					exitPreds = append(exitPreds, i)
				} else {
					m.Terminate(b, dxil.Term{Kind: dxil.TermBr, True: t})
					if t == exitBlock {
						exitPreds = append(exitPreds, i)
					}
				}
			case 0x04: // s_cbranch_scc0 (saute si scc == 0)
				emitCondBranch(scc, cb.fallBlk, cb.targetBlk)
			case 0x05: // s_cbranch_scc1 (saute si scc == 1)
				emitCondBranch(scc, cb.targetBlk, cb.fallBlk)
			case 0x06: // s_cbranch_vccz (saute si vcc == 0)
				emitCondBranch(vcc, cb.fallBlk, cb.targetBlk)
			case 0x07: // s_cbranch_vccnz (saute si vcc == 1)
				emitCondBranch(vcc, cb.targetBlk, cb.fallBlk)
			case 0x08: // s_cbranch_execz (saute si exec == 0)
				emitCondBranch(execMask, cb.fallBlk, cb.targetBlk)
			case 0x09: // s_cbranch_execnz (saute si exec == 1)
				emitCondBranch(execMask, cb.targetBlk, cb.fallBlk)
			default: // chute vers bloc suivant ou sortie
				t := resolveDX(cb.fallBlk)
				m.Terminate(b, dxil.Term{Kind: dxil.TermBr, True: t})
				if t == exitBlock {
					exitPreds = append(exitPreds, i)
				}
			}
		}

		// Passe 3 : câblage complet de tous les nœuds Phi (y compris les back-edges de boucles)
		for i := range cfgBlocks {
			if blkPhis[i] == nil {
				continue
			}
			var predBlocks []int
			var predStates []dxilRegState
			if i == 0 && entryHasPred {
				predBlocks = append(predBlocks, sh.Entry)
				predStates = append(predStates, entryState)
			}
			for _, p := range cfgBlocks[i].preds {
				if cfgBlocks[p].reachable {
					predBlocks = append(predBlocks, cfgBlocks[p].dxBlock)
					predStates = append(predStates, exitStates[p])
				}
			}
			wireBlockPhis(m, blkPhis[i], predBlocks, predStates)
		}

		// Fusion des sorties (expPos / expParam / expMRT) dans exitBlock
		b = exitBlock
		if len(exitPreds) == 1 {
			loadState(exitStates[exitPreds[0]])
		} else if len(exitPreds) > 1 {
			exitPhis := allocExportPhis(m, sh.T.F32, exitBlock, dirty)
			predBlocks := make([]int, len(exitPreds))
			predStates := make([]dxilRegState, len(exitPreds))
			for k, p := range exitPreds {
				predBlocks[k] = cfgBlocks[p].dxBlock
				predStates[k] = exitStates[p]
			}
			wireExportPhis(m, exitPhis, predBlocks, predStates)
			loadState(overlayPhis(entryState, exitPhis))
		} else {
			loadState(entryState)
		}
	}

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
			for col := uint8(0); col < el.Cols; col++ {
				if el.Comp != 9 {
					sh.StoreOutputI32(b, uint32(sigID), zeroI32, col, asI32(src[col]))
				} else {
					sh.StoreOutputF32(b, uint32(sigID), zeroI32, col, src[col])
				}
			}
		}
	} else if stg == dxil.StageMS {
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
			for col := uint8(0); col < el.Cols; col++ {
				if el.Comp != 9 {
					sh.StoreVertexOutputI32(b, uint32(sigID), zeroI32, col, asI32(src[col]), meshTid)
				} else {
					sh.StoreVertexOutput(b, uint32(sigID), zeroI32, col, src[col], meshTid)
				}
			}
		}
	} else if stg == dxil.StagePS {
		for sigID, el := range sh.Outputs {
			rt := int(el.Row)
			if rt < 0 || rt >= 4 {
				rt = 0
			}
			for col := uint8(0); col < el.Cols; col++ {
				if el.Comp != 9 {
					sh.StoreOutputI32(b, uint32(sigID), zeroI32, col, asI32(expMRT[rt][col]))
				} else {
					sh.StoreOutputF32(b, uint32(sigID), zeroI32, col, expMRT[rt][col])
				}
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

// gfx10BufferFormat décode le numéro de format MTBUF (UfmtGFX10 / SIDefines.h) en largeurs de canaux (en bits)
// et type numérique : 0=Unorm, 1=Snorm, 2=Uscaled, 3=Sscaled, 4=Uint, 5=Sint, 6=Float.
func gfx10BufferFormat(format uint32) ([]uint32, uint8) {
	if format == 0 {
		return nil, 0
	}
	norm := []uint8{0, 1, 2, 3, 4, 5}
	all := []uint8{0, 1, 2, 3, 4, 5, 6}
	wide := []uint8{4, 5, 6}
	type fam struct {
		bits []uint32
		nums []uint8
	}
	families := [...]fam{
		{[]uint32{8}, norm},
		{[]uint32{16}, all},
		{[]uint32{8, 8}, norm},
		{[]uint32{32}, wide},
		{[]uint32{16, 16}, all},
		{[]uint32{11, 11, 10}, all},
		{[]uint32{10, 11, 11}, all},
		{[]uint32{2, 10, 10, 10}, norm},
		{[]uint32{10, 10, 10, 2}, norm},
		{[]uint32{8, 8, 8, 8}, norm},
		{[]uint32{32, 32}, wide},
		{[]uint32{16, 16, 16, 16}, all},
		{[]uint32{32, 32, 32}, wide},
		{[]uint32{32, 32, 32, 32}, wide},
	}
	n := int(format - 1)
	for _, f := range families {
		if n < len(f.nums) {
			return f.bits, f.nums[n]
		}
		n -= len(f.nums)
	}
	return nil, 0
}
