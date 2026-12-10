package shader

import (
	"sort"

	"github.com/Archivist-Atlas/gta-vi-astral/pkg/dxil"
)

type dxilCFGBlock struct {
	start     int
	end       int
	termOp    uint32 // 0=fallthrough, 0x01=endpgm, 0x02=branch, 0x04..0x09=cbranch
	targetBlk int    // -1 = sortie (exitBlock)
	fallBlk   int    // -1 = sortie (exitBlock)
	preds     []int
	reachable bool
	dxBlock   int
}

type dxilDirtyRegs struct {
	s           [106]bool
	v           [256]bool
	scc         bool
	vcc         bool
	exec        bool
	hasBackEdge bool
	expPos      bool
	expParam    [8]bool
	expMRT      [4]bool
}

type dxilRegState struct {
	s         [106]dxil.V
	descSlot  [106]dxil.V
	descValid [106]bool
	v         [256]dxil.V
	scc      dxil.V
	vcc      dxil.V
	exec     dxil.V
	loopIter dxil.V
	expPos   [4]dxil.V
	expParam [8][4]dxil.V
	expMRT   [4][4]dxil.V
}

type dxilBlockPhis struct {
	s           map[int]dxil.V
	descSlot    map[int]dxil.V
	v           map[int]dxil.V
	hasSCC      bool
	scc         dxil.V
	hasVCC      bool
	vcc         dxil.V
	hasExec     bool
	exec        dxil.V
	hasLoopIter bool
	loopIter    dxil.V
	hasPos      bool
	expPos      [4]dxil.V
	expParam    map[int][4]dxil.V
	expMRT      map[int][4]dxil.V
}

func isBranchSOPP(op uint32) bool {
	return op == 0x02 || (op >= 0x04 && op <= 0x09)
}

// buildDXILCFG découpe une liste d'instructions RDNA2/GFX10 en blocs de base avec
// arêtes de branchement exactes et calcul d'atteignabilité depuis PC=0.
func buildDXILCFG(insts []GFX10Inst) []dxilCFGBlock {
	if len(insts) == 0 {
		return nil
	}
	pcOf := make([]int, len(insts))
	pcToIdx := make(map[int]int, len(insts))
	pc := 0
	for i, ins := range insts {
		pcOf[i] = pc
		pcToIdx[pc] = i
		sz := int(ins.Size)
		if sz <= 0 {
			sz = 4
		}
		pc += sz
	}

	leaderMap := map[int]bool{0: true}
	hasBranch := false
	for i, ins := range insts {
		if ins.Encoding != EncSOPP {
			continue
		}
		op := (ins.Word0 >> 16) & 0x7F
		if op == 0x01 { // s_endpgm
			if i+1 < len(insts) {
				leaderMap[i+1] = true
			}
		} else if isBranchSOPP(op) {
			hasBranch = true
			simm := int(int16(ins.Word0 & 0xFFFF))
			sz := int(ins.Size)
			if sz <= 0 {
				sz = 4
			}
			targetPC := pcOf[i] + sz + simm*4
			if tIdx, ok := pcToIdx[targetPC]; ok {
				leaderMap[tIdx] = true
			}
			if i+1 < len(insts) {
				leaderMap[i+1] = true
			}
		}
	}

	if !hasBranch {
		return []dxilCFGBlock{{start: 0, end: len(insts), reachable: true, targetBlk: -1, fallBlk: -1}}
	}

	leaders := make([]int, 0, len(leaderMap))
	for idx := range leaderMap {
		leaders = append(leaders, idx)
	}
	sort.Ints(leaders)

	idxToBlk := make(map[int]int, len(leaders))
	blocks := make([]dxilCFGBlock, len(leaders))
	for bi, st := range leaders {
		end := len(insts)
		if bi+1 < len(leaders) {
			end = leaders[bi+1]
		}
		idxToBlk[st] = bi
		blocks[bi] = dxilCFGBlock{
			start:     st,
			end:       end,
			targetBlk: -1,
			fallBlk:   -1,
		}
	}

	addPred := func(dst, src int) {
		if dst < 0 || dst >= len(blocks) {
			return
		}
		for _, p := range blocks[dst].preds {
			if p == src {
				return
			}
		}
		blocks[dst].preds = append(blocks[dst].preds, src)
	}

	for bi := range blocks {
		cb := &blocks[bi]
		if cb.end <= cb.start {
			continue
		}
		lastIdx := cb.end - 1
		last := insts[lastIdx]
		if last.Encoding == EncSOPP {
			op := (last.Word0 >> 16) & 0x7F
			if op == 0x01 {
				cb.termOp = op
				continue
			}
			if isBranchSOPP(op) {
				cb.termOp = op
				simm := int(int16(last.Word0 & 0xFFFF))
				sz := int(last.Size)
				if sz <= 0 {
					sz = 4
				}
				targetPC := pcOf[lastIdx] + sz + simm*4
				if tIdx, ok := pcToIdx[targetPC]; ok {
					if tb, ok2 := idxToBlk[tIdx]; ok2 {
						cb.targetBlk = tb
					}
				}
				if op != 0x02 && bi+1 < len(blocks) {
					cb.fallBlk = bi + 1
				}
				continue
			}
		}
		if bi+1 < len(blocks) {
			cb.fallBlk = bi + 1
		}
	}

	// BFS d'atteignabilité depuis le bloc 0
	queue := []int{0}
	blocks[0].reachable = true
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		cb := &blocks[cur]
		visitSucc := func(s int) {
			if s >= 0 && s < len(blocks) {
				addPred(s, cur)
				if !blocks[s].reachable {
					blocks[s].reachable = true
					queue = append(queue, s)
				}
			}
		}
		if cb.termOp == 0x02 {
			visitSucc(cb.targetBlk)
		} else if isBranchSOPP(cb.termOp) {
			visitSucc(cb.targetBlk)
			visitSucc(cb.fallBlk)
		} else if cb.termOp == 0 {
			visitSucc(cb.fallBlk)
		}
	}
	return blocks
}

func analyzeDirtyRegs(insts []GFX10Inst, blocks []dxilCFGBlock) dxilDirtyRegs {
	var d dxilDirtyRegs
	markS := func(r uint32) {
		if r < 106 {
			d.s[r] = true
		} else if r == 106 || r == 107 {
			d.vcc = true
		} else if r == 126 || r == 127 {
			d.exec = true
		}
	}
	markV := func(r uint32) {
		if r < 256 {
			d.v[r] = true
		}
	}
	for bi, cb := range blocks {
		if !cb.reachable {
			continue
		}
		if cb.targetBlk >= 0 && cb.targetBlk <= bi {
			d.hasBackEdge = true
		}
		for i := cb.start; i < cb.end; i++ {
			ins := insts[i]
			switch ins.Encoding {
			case EncSOP1:
				op := (ins.Word0 >> 8) & 0xFF
				sdst := (ins.Word0 >> 16) & 0x7F
				markS(sdst)
				if op == 0x04 && sdst+1 < 106 {
					d.s[sdst+1] = true
				}
				if op >= 0x20 && op <= 0x27 {
					d.exec = true
					d.scc = true
				}
			case EncSOPK:
				op := (ins.Word0 >> 23) & 0x1F
				sdst := (ins.Word0 >> 16) & 0x7F
				if op == 0x02 {
					d.scc = true
				} else {
					markS(sdst)
				}
			case EncSOP2:
				sdst := (ins.Word0 >> 16) & 0x7F
				markS(sdst)
				d.scc = true
			case EncSOPC:
				d.scc = true
			case EncVOP1:
				op := (ins.Word0 >> 9) & 0xFF
				vdst := (ins.Word0 >> 17) & 0xFF
				if op == 0x02 {
					markS(vdst)
				} else {
					markV(vdst)
				}
			case EncVOP2:
				vdst := (ins.Word0 >> 17) & 0xFF
				markV(vdst)
			case EncVOPC:
				op := (ins.Word0 >> 17) & 0xFF
				if (op >= 0x10 && op < 0x20) || (op >= 0x30 && op < 0x40) || (op >= 0x90 && op < 0xA0) || (op >= 0xD0 && op < 0xE0) {
					d.exec = true
				} else {
					d.vcc = true
				}
			case EncVOP3:
				op := (ins.Word0 >> 16) & 0x3FF
				if (op >= 0x10 && op < 0x20) || (op >= 0x30 && op < 0x40) || (op >= 0x90 && op < 0xA0) || (op >= 0xD0 && op < 0xE0) {
					d.exec = true
				}
				vdst := ins.Word0 & 0xFF
				if op < 0x100 {
					markS(vdst)
				} else if op == 0x182 { // v_readfirstlane_b32 en VOP3
					markS(vdst)
				} else {
					markV(vdst)
				}
			case EncSMEM:
				sdata := (ins.Word0 >> 6) & 0x7F
				for k := uint32(0); k < 16 && sdata+k < 106; k++ {
					d.s[sdata+k] = true
				}
			case EncMUBUF, EncMTBUF, EncMIMG:
				vdata := (ins.Word1 >> 8) & 0xFF
				for k := uint32(0); k < 4; k++ {
					markV((vdata + k) & 0xFF)
				}
			case EncDS:
				vdst := (ins.Word1 >> 24) & 0xFF
				markV(vdst)
				markV((vdst + 1) & 0xFF)
			case EncVINTRP:
				vdst := (ins.Word0 >> 18) & 0xFF
				markV(vdst)
			case EncEXP:
				target := (ins.Word0 >> 4) & 0x3F
				if target == 12 {
					d.expPos = true
				} else if target >= 32 && target < 40 {
					d.expParam[target-32] = true
				} else if target < 4 {
					d.expMRT[target] = true
				}
			}
		}
	}
	return d
}

func allocBlockPhis(m *dxil.Module, i32T, i1T, f32T dxil.Ty, blk int, dirty dxilDirtyRegs) *dxilBlockPhis {
	bp := &dxilBlockPhis{
		s:        make(map[int]dxil.V),
		descSlot: make(map[int]dxil.V),
		v:        make(map[int]dxil.V),
		expParam: make(map[int][4]dxil.V),
		expMRT:   make(map[int][4]dxil.V),
	}
	for i := 0; i < 106; i++ {
		if dirty.s[i] {
			bp.s[i] = m.Phi(blk, i32T)
			bp.descSlot[i] = m.Phi(blk, i32T)
		}
	}
	for i := 0; i < 256; i++ {
		if dirty.v[i] {
			bp.v[i] = m.Phi(blk, i32T)
		}
	}
	if dirty.scc {
		bp.hasSCC = true
		bp.scc = m.Phi(blk, i1T)
	}
	if dirty.vcc {
		bp.hasVCC = true
		bp.vcc = m.Phi(blk, i1T)
	}
	if dirty.exec {
		bp.hasExec = true
		bp.exec = m.Phi(blk, i1T)
	}
	if dirty.hasBackEdge {
		bp.hasLoopIter = true
		bp.loopIter = m.Phi(blk, i32T)
	}
	if dirty.expPos {
		bp.hasPos = true
		for c := 0; c < 4; c++ {
			bp.expPos[c] = m.Phi(blk, f32T)
		}
	}
	for p := 0; p < 8; p++ {
		if dirty.expParam[p] {
			var arr [4]dxil.V
			for c := 0; c < 4; c++ {
				arr[c] = m.Phi(blk, f32T)
			}
			bp.expParam[p] = arr
		}
	}
	for rt := 0; rt < 4; rt++ {
		if dirty.expMRT[rt] {
			var arr [4]dxil.V
			for c := 0; c < 4; c++ {
				arr[c] = m.Phi(blk, f32T)
			}
			bp.expMRT[rt] = arr
		}
	}
	return bp
}

func allocExportPhis(m *dxil.Module, f32T dxil.Ty, blk int, dirty dxilDirtyRegs) *dxilBlockPhis {
	bp := &dxilBlockPhis{
		expParam: make(map[int][4]dxil.V),
		expMRT:   make(map[int][4]dxil.V),
	}
	if dirty.expPos {
		bp.hasPos = true
		for c := 0; c < 4; c++ {
			bp.expPos[c] = m.Phi(blk, f32T)
		}
	}
	for p := 0; p < 8; p++ {
		if dirty.expParam[p] {
			var arr [4]dxil.V
			for c := 0; c < 4; c++ {
				arr[c] = m.Phi(blk, f32T)
			}
			bp.expParam[p] = arr
		}
	}
	for rt := 0; rt < 4; rt++ {
		if dirty.expMRT[rt] {
			var arr [4]dxil.V
			for c := 0; c < 4; c++ {
				arr[c] = m.Phi(blk, f32T)
			}
			bp.expMRT[rt] = arr
		}
	}
	return bp
}

func overlayPhis(base dxilRegState, bp *dxilBlockPhis) dxilRegState {
	st := base
	for idx, phi := range bp.s {
		st.s[idx] = phi
	}
	for idx, phi := range bp.descSlot {
		st.descSlot[idx] = phi
		st.descValid[idx] = true
	}
	for idx, phi := range bp.v {
		st.v[idx] = phi
	}
	if bp.hasSCC {
		st.scc = bp.scc
	}
	if bp.hasVCC {
		st.vcc = bp.vcc
	}
	if bp.hasExec {
		st.exec = bp.exec
	}
	if bp.hasLoopIter {
		st.loopIter = bp.loopIter
	}
	if bp.hasPos {
		st.expPos = bp.expPos
	}
	for p, arr := range bp.expParam {
		st.expParam[p] = arr
	}
	for rt, arr := range bp.expMRT {
		st.expMRT[rt] = arr
	}
	return st
}

func wireBlockPhis(m *dxil.Module, bp *dxilBlockPhis, predBlocks []int, predStates []dxilRegState) {
	inc := make([]dxil.PhiIncoming, len(predBlocks))
	for idx, phi := range bp.s {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].s[idx], Block: pb}
		}
		m.SetPhi(phi, inc)
	}
	for idx, phi := range bp.descSlot {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].descSlot[idx], Block: pb}
		}
		m.SetPhi(phi, inc)
	}
	for idx, phi := range bp.v {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].v[idx], Block: pb}
		}
		m.SetPhi(phi, inc)
	}
	if bp.hasSCC {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].scc, Block: pb}
		}
		m.SetPhi(bp.scc, inc)
	}
	if bp.hasVCC {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].vcc, Block: pb}
		}
		m.SetPhi(bp.vcc, inc)
	}
	if bp.hasExec {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].exec, Block: pb}
		}
		m.SetPhi(bp.exec, inc)
	}
	if bp.hasLoopIter {
		for k, pb := range predBlocks {
			inc[k] = dxil.PhiIncoming{Val: predStates[k].loopIter, Block: pb}
		}
		m.SetPhi(bp.loopIter, inc)
	}
	wireExportPhis(m, bp, predBlocks, predStates)
}

func wireExportPhis(m *dxil.Module, bp *dxilBlockPhis, predBlocks []int, predStates []dxilRegState) {
	inc := make([]dxil.PhiIncoming, len(predBlocks))
	if bp.hasPos {
		for c := 0; c < 4; c++ {
			for k, pb := range predBlocks {
				inc[k] = dxil.PhiIncoming{Val: predStates[k].expPos[c], Block: pb}
			}
			m.SetPhi(bp.expPos[c], inc)
		}
	}
	for p, arr := range bp.expParam {
		for c := 0; c < 4; c++ {
			for k, pb := range predBlocks {
				inc[k] = dxil.PhiIncoming{Val: predStates[k].expParam[p][c], Block: pb}
			}
			m.SetPhi(arr[c], inc)
		}
	}
	for rt, arr := range bp.expMRT {
		for c := 0; c < 4; c++ {
			for k, pb := range predBlocks {
				inc[k] = dxil.PhiIncoming{Val: predStates[k].expMRT[rt][c], Block: pb}
			}
			m.SetPhi(arr[c], inc)
		}
	}
}
