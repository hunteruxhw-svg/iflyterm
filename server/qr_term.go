package main

import (
	"errors"
	"strings"
)

// Pure-Go zero-dependency ISO/IEC 18004 QR Code generator (Byte mode, ECC Level L,
// Versions 1..20, up to 858 UTF-8 bytes) rendered with Unicode half-block characters
// so users can scan both auth.ifly.qzz.io/authorize and iflyterm://pair URIs directly
// from Windows Terminal / macOS Terminal / Linux SSH shells.

var (
	qrGFExp [512]byte
	qrGFLog [256]byte
)

func init() {
	v := 1
	for i := 0; i < 255; i++ {
		qrGFExp[i] = byte(v)
		qrGFLog[v] = byte(i)
		v <<= 1
		if v&0x100 != 0 {
			v ^= 0x11d
		}
	}
	for i := 255; i < 512; i++ {
		qrGFExp[i] = qrGFExp[i-255]
	}
}

func qrGFMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return qrGFExp[int(qrGFLog[a])+int(qrGFLog[b])]
}

func qrRSGenerator(degree int) []byte {
	poly := []byte{1}
	for i := 0; i < degree; i++ {
		next := make([]byte, len(poly)+1)
		factor := qrGFExp[i]
		for j := range poly {
			next[j] ^= poly[j]
			next[j+1] ^= qrGFMul(poly[j], factor)
		}
		poly = next
	}
	return poly
}

func qrRSEncode(data []byte, ecLen int) []byte {
	gen := qrRSGenerator(ecLen)
	rem := make([]byte, ecLen)
	for _, d := range data {
		factor := d ^ rem[0]
		copy(rem, rem[1:])
		rem[ecLen-1] = 0
		if factor != 0 {
			for j := 0; j < ecLen; j++ {
				rem[j] ^= qrGFMul(gen[j+1], factor)
			}
		}
	}
	return rem
}

type qrBlockGroup struct {
	count int
	dc    int
}

type qrVersionSpec struct {
	ecPerBlock int
	groups     []qrBlockGroup
	align      []int
}

// ISO/IEC 18004 Table 9 & Annex E — ECC Level L, Versions 1..20.
var qrVersionsL = []qrVersionSpec{
	{}, // 0 unused
	{7, []qrBlockGroup{{1, 19}}, nil},
	{10, []qrBlockGroup{{1, 34}}, []int{6, 18}},
	{15, []qrBlockGroup{{1, 55}}, []int{6, 22}},
	{20, []qrBlockGroup{{1, 80}}, []int{6, 26}},
	{26, []qrBlockGroup{{1, 108}}, []int{6, 30}},
	{18, []qrBlockGroup{{2, 68}}, []int{6, 34}},
	{20, []qrBlockGroup{{2, 78}}, []int{6, 22, 38}},
	{24, []qrBlockGroup{{2, 97}}, []int{6, 24, 42}},
	{30, []qrBlockGroup{{2, 116}}, []int{6, 26, 46}},
	{18, []qrBlockGroup{{2, 68}, {2, 69}}, []int{6, 28, 50}},
	{20, []qrBlockGroup{{4, 81}}, []int{6, 30, 54}},
	{24, []qrBlockGroup{{2, 92}, {2, 93}}, []int{6, 32, 58}},
	{26, []qrBlockGroup{{4, 107}}, []int{6, 34, 62}},
	{30, []qrBlockGroup{{3, 115}, {1, 116}}, []int{6, 26, 46, 66}},
	{22, []qrBlockGroup{{5, 87}, {1, 88}}, []int{6, 26, 48, 70}},
	{24, []qrBlockGroup{{5, 98}, {1, 99}}, []int{6, 26, 50, 74}},
	{28, []qrBlockGroup{{1, 107}, {5, 108}}, []int{6, 30, 54, 78}},
	{30, []qrBlockGroup{{5, 120}, {1, 121}}, []int{6, 30, 56, 82}},
	{28, []qrBlockGroup{{3, 113}, {4, 114}}, []int{6, 30, 58, 86}},
	{28, []qrBlockGroup{{3, 107}, {5, 108}}, []int{6, 34, 62, 90}},
}

func qrTotalDataBytes(ver int) int {
	sum := 0
	for _, g := range qrVersionsL[ver].groups {
		sum += g.count * g.dc
	}
	return sum
}

func qrSelectVersion(byteLen int) (int, error) {
	for v := 1; v < len(qrVersionsL); v++ {
		countBits := 8
		if v >= 10 {
			countBits = 16
		}
		neededBytes := (4 + countBits + byteLen*8 + 7) / 8
		if neededBytes <= qrTotalDataBytes(v) {
			return v, nil
		}
	}
	return 0, errors.New("QR payload too long")
}

func qrEncodeDataCodewords(data []byte, ver int) []byte {
	capBytes := qrTotalDataBytes(ver)
	bits := make([]byte, 0, capBytes*8)
	pushBits := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, byte((val>>uint(i))&1))
		}
	}
	// Byte mode (0100)
	pushBits(0x4, 4)
	countBits := 8
	if ver >= 10 {
		countBits = 16
	}
	pushBits(len(data), countBits)
	for _, b := range data {
		pushBits(int(b), 8)
	}
	termLen := capBytes*8 - len(bits)
	if termLen > 4 {
		termLen = 4
	}
	pushBits(0, termLen)
	for len(bits)%8 != 0 {
		bits = append(bits, 0)
	}
	out := make([]byte, capBytes)
	idx := 0
	for i := 0; i < len(bits); i += 8 {
		var b byte
		for j := 0; j < 8; j++ {
			b = (b << 1) | bits[i+j]
		}
		out[idx] = b
		idx++
	}
	pads := [2]byte{0xec, 0x11}
	for p := 0; idx < capBytes; p++ {
		out[idx] = pads[p&1]
		idx++
	}
	return out
}

func qrInterleaveBlocks(dataBytes []byte, ver int) []byte {
	spec := qrVersionsL[ver]
	var dataBlocks [][]byte
	var ecBlocks [][]byte
	offset := 0
	maxDC := 0
	for _, g := range spec.groups {
		for i := 0; i < g.count; i++ {
			blk := dataBytes[offset : offset+g.dc]
			offset += g.dc
			dataBlocks = append(dataBlocks, blk)
			ecBlocks = append(ecBlocks, qrRSEncode(blk, spec.ecPerBlock))
			if g.dc > maxDC {
				maxDC = g.dc
			}
		}
	}
	res := make([]byte, 0, len(dataBytes)+len(ecBlocks)*spec.ecPerBlock)
	for i := 0; i < maxDC; i++ {
		for _, b := range dataBlocks {
			if i < len(b) {
				res = append(res, b[i])
			}
		}
	}
	for i := 0; i < spec.ecPerBlock; i++ {
		for _, b := range ecBlocks {
			res = append(res, b[i])
		}
	}
	return res
}

func qrFormatInfoBitsL(mask int) int {
	// ECC Level L => 01
	data := (0x01 << 3) | (mask & 7)
	rem := data << 10
	for i := 14; i >= 10; i-- {
		if (rem>>uint(i))&1 != 0 {
			rem ^= 0x537 << uint(i-10)
		}
	}
	return ((data << 10) | rem) ^ 0x5412
}

func qrVersionInfoBits(ver int) int {
	rem := ver << 12
	for i := 17; i >= 12; i-- {
		if (rem>>uint(i))&1 != 0 {
			rem ^= 0x1f25 << uint(i-12)
		}
	}
	return (ver << 12) | rem
}

type qrMatrix struct {
	size   int
	mod    [][]byte
	isFunc [][]byte
}

func qrCreateMatrix(ver int) qrMatrix {
	size := ver*4 + 17
	mod := make([][]byte, size)
	isFunc := make([][]byte, size)
	for i := 0; i < size; i++ {
		mod[i] = make([]byte, size)
		isFunc[i] = make([]byte, size)
	}
	setFunc := func(r, c int, dark bool) {
		if r >= 0 && r < size && c >= 0 && c < size {
			if dark {
				mod[r][c] = 1
			} else {
				mod[r][c] = 0
			}
			isFunc[r][c] = 1
		}
	}
	drawFinder := func(tr, tc int) {
		for dr := -1; dr <= 7; dr++ {
			for dc := -1; dc <= 7; dc++ {
				r, c := tr+dr, tc+dc
				if r < 0 || r >= size || c < 0 || c >= size {
					continue
				}
				inOuter := dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6
				dark := inOuter && (dr == 0 || dr == 6 || dc == 0 || dc == 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4))
				setFunc(r, c, dark)
			}
		}
	}
	drawFinder(0, 0)
	drawFinder(0, size-7)
	drawFinder(size-7, 0)

	for i := 8; i < size-8; i++ {
		setFunc(6, i, i%2 == 0)
		setFunc(i, 6, i%2 == 0)
	}
	centers := qrVersionsL[ver].align
	for _, r := range centers {
		for _, c := range centers {
			if (r <= 8 && c <= 8) || (r <= 8 && c >= size-8) || (r >= size-8 && c <= 8) {
				continue
			}
			for dr := -2; dr <= 2; dr++ {
				for dc := -2; dc <= 2; dc++ {
					ar, ac := dr, dc
					if ar < 0 {
						ar = -ar
					}
					if ac < 0 {
						ac = -ac
					}
					dist := ar
					if ac > dist {
						dist = ac
					}
					setFunc(r+dr, c+dc, dist != 1)
				}
			}
		}
	}
	for i := 0; i <= 8; i++ {
		if i != 6 {
			setFunc(8, i, false)
			setFunc(i, 8, false)
		}
	}
	for i := 0; i < 8; i++ {
		setFunc(8, size-1-i, false)
		setFunc(size-1-i, 8, false)
	}
	setFunc(size-8, 8, true)

	if ver >= 7 {
		vBits := qrVersionInfoBits(ver)
		for i := 0; i < 18; i++ {
			dark := (vBits>>uint(i))&1 == 1
			a := size - 11 + (i % 3)
			b := i / 3
			setFunc(a, b, dark)
			setFunc(b, a, dark)
		}
	}
	return qrMatrix{size: size, mod: mod, isFunc: isFunc}
}

func qrPlaceData(m qrMatrix, codewords []byte) {
	bitIdx := 0
	totalBits := len(codewords) * 8
	upward := true
	for right := m.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < m.size; vert++ {
			r := vert
			if upward {
				r = m.size - 1 - vert
			}
			for j := 0; j < 2; j++ {
				c := right - j
				if m.isFunc[r][c] != 0 {
					continue
				}
				var dark byte
				if bitIdx < totalBits {
					dark = (codewords[bitIdx>>3] >> uint(7-(bitIdx&7))) & 1
					bitIdx++
				}
				m.mod[r][c] = dark
			}
		}
		upward = !upward
	}
}

var qrFormatTLCoords = [15][2]int{
	{8, 0}, {8, 1}, {8, 2}, {8, 3}, {8, 4}, {8, 5}, {8, 7}, {8, 8},
	{7, 8}, {5, 8}, {4, 8}, {3, 8}, {2, 8}, {1, 8}, {0, 8},
}

func qrApplyMask(base qrMatrix, mask int) [][]byte {
	out := make([][]byte, base.size)
	for r := 0; r < base.size; r++ {
		out[r] = make([]byte, base.size)
		copy(out[r], base.mod[r])
		for c := 0; c < base.size; c++ {
			if base.isFunc[r][c] != 0 {
				continue
			}
			var inv bool
			switch mask {
			case 0:
				inv = (r+c)%2 == 0
			case 1:
				inv = r%2 == 0
			case 2:
				inv = c%3 == 0
			case 3:
				inv = (r+c)%3 == 0
			case 4:
				inv = ((r/2)+(c/3))%2 == 0
			case 5:
				inv = ((r*c)%2)+((r*c)%3) == 0
			case 6:
				inv = (((r*c)%2)+((r*c)%3))%2 == 0
			case 7:
				inv = (((r+c)%2)+((r*c)%3))%2 == 0
			}
			if inv {
				out[r][c] ^= 1
			}
		}
	}
	fmtBits := qrFormatInfoBitsL(mask)
	for i := 0; i < 15; i++ {
		dark := byte((fmtBits >> uint(14-i)) & 1)
		out[qrFormatTLCoords[i][0]][qrFormatTLCoords[i][1]] = dark
		if i < 7 {
			out[base.size-1-i][8] = dark
		} else {
			out[8][base.size-15+i] = dark
		}
	}
	return out
}

func qrPenaltyScore(grid [][]byte) int {
	n := len(grid)
	score := 0
	for r := 0; r < n; r++ {
		run := 1
		for c := 1; c < n; c++ {
			if grid[r][c] == grid[r][c-1] {
				run++
				if run == 5 {
					score += 3
				} else if run > 5 {
					score++
				}
			} else {
				run = 1
			}
		}
	}
	for c := 0; c < n; c++ {
		run := 1
		for r := 1; r < n; r++ {
			if grid[r][c] == grid[r-1][c] {
				run++
				if run == 5 {
					score += 3
				} else if run > 5 {
					score++
				}
			} else {
				run = 1
			}
		}
	}
	for r := 0; r < n-1; r++ {
		for c := 0; c < n-1; c++ {
			v := grid[r][c]
			if v == grid[r][c+1] && v == grid[r+1][c] && v == grid[r+1][c+1] {
				score += 3
			}
		}
	}
	matchFinderLike := func(arr []byte) int {
		hits := 0
		for i := 0; i <= len(arr)-11; i++ {
			if (arr[i] == 1 && arr[i+1] == 0 && arr[i+2] == 1 && arr[i+3] == 1 &&
				arr[i+4] == 1 && arr[i+5] == 0 && arr[i+6] == 1 && arr[i+7] == 0 &&
				arr[i+8] == 0 && arr[i+9] == 0 && arr[i+10] == 0) ||
				(arr[i] == 0 && arr[i+1] == 0 && arr[i+2] == 0 && arr[i+3] == 0 &&
					arr[i+4] == 1 && arr[i+5] == 0 && arr[i+6] == 1 && arr[i+7] == 1 &&
					arr[i+8] == 1 && arr[i+9] == 0 && arr[i+10] == 1) {
				hits++
			}
		}
		return hits
	}
	colBuf := make([]byte, n)
	for i := 0; i < n; i++ {
		score += matchFinderLike(grid[i]) * 40
		for r := 0; r < n; r++ {
			colBuf[r] = grid[r][i]
		}
		score += matchFinderLike(colBuf) * 40
	}
	dark := 0
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			dark += int(grid[r][c])
		}
	}
	pct := (dark * 100) / (n * n)
	diff := pct - 50
	if diff < 0 {
		diff = -diff
	}
	score += (diff / 5) * 10
	return score
}

func encodeQRMatrix(text string) ([][]byte, error) {
	data := []byte(text)
	ver, err := qrSelectVersion(len(data))
	if err != nil {
		return nil, err
	}
	cw := qrInterleaveBlocks(qrEncodeDataCodewords(data, ver), ver)
	base := qrCreateMatrix(ver)
	qrPlaceData(base, cw)

	bestScore := int(^uint(0) >> 1)
	var best [][]byte
	for m := 0; m < 8; m++ {
		cand := qrApplyMask(base, m)
		s := qrPenaltyScore(cand)
		if s < bestScore {
			bestScore = s
			best = cand
		}
	}
	return best, nil
}

// renderTerminalQR renders text as a compact UTF-8 half-block QR code suitable for
// dark-background terminals (light foreground blocks represent white modules and
// spaces represent dark modules, with a 2-module white quiet zone for reliable phone scanning).
func renderTerminalQR(text string) (string, error) {
	grid, err := encodeQRMatrix(text)
	if err != nil {
		return "", err
	}
	n := len(grid)
	const qz = 2
	total := n + qz*2
	isWhite := func(r, c int) bool {
		mr, mc := r-qz, c-qz
		if mr < 0 || mr >= n || mc < 0 || mc >= n {
			return true
		}
		return grid[mr][mc] == 0
	}
	var sb strings.Builder
	for r := 0; r < total; r += 2 {
		sb.WriteString("  ")
		for c := 0; c < total; c++ {
			top := isWhite(r, c)
			bot := true
			if r+1 < total {
				bot = isWhite(r+1, c)
			}
			switch {
			case top && bot:
				sb.WriteRune('█')
			case top && !bot:
				sb.WriteRune('▀')
			case !top && bot:
				sb.WriteRune('▄')
			default:
				sb.WriteRune(' ')
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String(), nil
}
