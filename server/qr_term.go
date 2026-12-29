package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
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

// qrQuietZoneForSize picks a 2-module quiet zone for compact QR matrices and
// tightens to 1 module for larger matrices (Version 6+, n >= 41) to save 2 rows
// and 2 columns on smaller terminal screens while keeping crisp edge contrast.
func qrQuietZoneForSize(n int) int {
	if n >= 41 {
		return 1
	}
	return 2
}

// renderTerminalQRMatrix renders a precomputed QR matrix with the specified quiet zone
// using UTF-8 half-block characters, returning the rendered string along with its
// terminal footprint in columns (including the 2-space left indent) and rows.
func renderTerminalQRMatrix(grid [][]byte, qz int) (rendered string, cols, rows int) {
	n := len(grid)
	if qz < 0 {
		qz = 0
	}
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
		rows++
	}
	cols = total + 2
	return sb.String(), cols, rows
}

func renderTerminalQRInfo(text string) (rendered string, grid [][]byte, cols, rows int, err error) {
	grid, err = encodeQRMatrix(text)
	if err != nil {
		return "", nil, 0, 0, err
	}
	qz := qrQuietZoneForSize(len(grid))
	rendered, cols, rows = renderTerminalQRMatrix(grid, qz)
	return rendered, grid, cols, rows, nil
}

// renderTerminalQR renders text as a compact UTF-8 half-block QR code suitable for
// dark-background terminals (light foreground blocks represent white modules and
// spaces represent dark modules, with an adaptive white quiet zone for phone scanning).
func renderTerminalQR(text string) (string, error) {
	rendered, _, _, _, err := renderTerminalQRInfo(text)
	return rendered, err
}

// detectTerminalSize returns the current interactive terminal dimensions in (cols, rows).
// It probes stdout, stderr, and the OS console/tty fallback so dimensions are still detected
// when stdout is piped (e.g. PowerShell `iflyterm pair | Out-Host`).
func detectTerminalSize() (cols, rows int, ok bool) {
	for _, f := range []*os.File{os.Stdout, os.Stderr} {
		if f == nil {
			continue
		}
		c, r, err := term.GetSize(int(f.Fd()))
		if err == nil && c > 0 && r > 0 {
			return c, r, true
		}
	}
	return detectTerminalSizeFallback()
}

// qrFitsTerminal reports whether a terminal QR of size (qrCols, qrRows) fits inside
// (termCols, termRows) with reserveRows left for header/status lines.
// Unknown terminal dimensions (<= 0) are treated as fitting to avoid unexpected
// browser launches in headless/non-TTY pipelines.
func qrFitsTerminal(qrCols, qrRows, termCols, termRows, reserveRows int) bool {
	if termCols <= 0 || termRows <= 0 {
		return true
	}
	if reserveRows < 0 {
		reserveRows = 0
	}
	return qrCols <= termCols && (qrRows+reserveRows) <= termRows
}

// renderQRSVG renders a QR matrix as a crisp standalone inline SVG with a standard
// 4-module white quiet zone. Consecutive dark modules on each row are merged into
// horizontal SVG path spans to keep the markup compact.
func renderQRSVG(grid [][]byte) string {
	n := len(grid)
	const qz = 4
	total := n + qz*2
	var path strings.Builder
	for r := 0; r < n; r++ {
		c := 0
		for c < n {
			if grid[r][c] == 0 {
				c++
				continue
			}
			start := c
			for c < n && grid[r][c] != 0 {
				c++
			}
			run := c - start
			fmt.Fprintf(&path, "M%d %dh%dv1h-%dz", start+qz, r+qz, run, run)
		}
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges" role="img" aria-label="iFlyTerm QR Code">`, total, total)
	sb.WriteString(`<rect width="100%" height="100%" fill="#ffffff"/>`)
	sb.WriteString(`<path fill="#111827" d="`)
	sb.WriteString(path.String())
	sb.WriteString(`"/></svg>`)
	return sb.String()
}

type browserQRPageOptions struct {
	Title          string
	Subtitle       string
	HighlightLabel string
	HighlightValue string
	DisplayLink    string
}

func renderBrowserQRHTML(grid [][]byte, opts browserQRPageOptions) string {
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = "iFlyTerm 扫码配对"
	}
	subtitle := strings.TrimSpace(opts.Subtitle)
	svg := renderQRSVG(grid)

	var sb strings.Builder
	sb.WriteString("<!DOCTYPE html>\n<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n")
	sb.WriteString("<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	sb.WriteString("<meta name=\"referrer\" content=\"no-referrer\">\n")
	sb.WriteString("<title>")
	sb.WriteString(html.EscapeString(title))
	sb.WriteString("</title>\n<style>\n")
	sb.WriteString(`*{box-sizing:border-box}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;padding:24px;background:#0f172a;color:#e2e8f0;font-family:-apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}
.card{width:100%;max-width:460px;background:#1e293b;border:1px solid rgba(148,163,184,.22);border-radius:18px;padding:24px 24px 20px;box-shadow:0 20px 50px rgba(0,0,0,.45);text-align:center}
.badge{display:inline-block;padding:4px 10px;border-radius:999px;background:rgba(56,189,248,.16);color:#7dd3fc;font-size:12px;font-weight:600;letter-spacing:.3px;margin-bottom:10px}
h1{margin:0 0 8px;font-size:20px;line-height:1.35;color:#f8fafc}
.sub{margin:0 0 16px;font-size:13px;line-height:1.6;color:#cbd5e1}
.hl{display:inline-flex;align-items:center;gap:8px;margin:0 0 14px;padding:8px 14px;border-radius:10px;background:rgba(15,23,42,.65);border:1px solid rgba(125,211,252,.28);font-size:13px;color:#cbd5e1}
.hl strong{font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:18px;letter-spacing:1.5px;color:#38bdf8}
.qr-wrap{margin:0 auto 14px;padding:10px;background:#ffffff;border-radius:14px;width:min(74vw,62vh,340px);max-width:100%;box-shadow:0 8px 24px rgba(0,0,0,.28)}
.qr-wrap svg{display:block;width:100%;height:auto}
.link-box{margin:0 0 12px;padding:10px 12px;border-radius:10px;background:#0f172a;border:1px solid rgba(148,163,184,.2);text-align:left;font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;font-size:11px;line-height:1.45;color:#94a3b8;word-break:break-all;user-select:all;max-height:84px;overflow:auto}
.foot{margin:0;font-size:12px;line-height:1.5;color:#94a3b8}
`)
	sb.WriteString("</style>\n</head>\n<body>\n<main class=\"card\">\n")
	sb.WriteString("<div class=\"badge\">iFlyTerm 高清二维码</div>\n")
	sb.WriteString("<h1>")
	sb.WriteString(html.EscapeString(title))
	sb.WriteString("</h1>\n")
	if subtitle != "" {
		sb.WriteString("<p class=\"sub\">")
		sb.WriteString(html.EscapeString(subtitle))
		sb.WriteString("</p>\n")
	}
	if strings.TrimSpace(opts.HighlightValue) != "" {
		sb.WriteString("<div class=\"hl\">")
		if strings.TrimSpace(opts.HighlightLabel) != "" {
			sb.WriteString("<span>")
			sb.WriteString(html.EscapeString(strings.TrimSpace(opts.HighlightLabel)))
			sb.WriteString("</span>")
		}
		sb.WriteString("<strong>")
		sb.WriteString(html.EscapeString(strings.TrimSpace(opts.HighlightValue)))
		sb.WriteString("</strong></div>\n")
	}
	sb.WriteString("<div class=\"qr-wrap\">")
	sb.WriteString(svg)
	sb.WriteString("</div>\n")
	if strings.TrimSpace(opts.DisplayLink) != "" {
		sb.WriteString("<div class=\"link-box\" title=\"点击全选复制\">")
		sb.WriteString(html.EscapeString(strings.TrimSpace(opts.DisplayLink)))
		sb.WriteString("</div>\n")
	}
	sb.WriteString("<p class=\"foot\">本页面仅在 127.0.0.1 内存中一次性生成，不写入磁盘；扫码完成后可直接关闭此标签页。</p>\n")
	sb.WriteString("</main>\n</body>\n</html>\n")
	return sb.String()
}

type ephemeralQRServer struct {
	URL       string
	ln        net.Listener
	srv       *http.Server
	fetchedCh chan struct{}
	fetchOnce sync.Once
	closeOnce sync.Once
}

func startEphemeralQRServer(htmlDoc string) (*ephemeralQRServer, error) {
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, fmt.Errorf("生成临时二维码路径失败: %w", err)
	}
	routePath := "/qr/" + hex.EncodeToString(rnd[:])

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("监听本机临时二维码端口失败: %w", err)
	}
	payloadBytes := []byte(htmlDoc)
	s := &ephemeralQRServer{
		URL:       "http://" + ln.Addr().String() + routePath,
		ln:        ln,
		fetchedCh: make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc(routePath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
		w.Header().Set("Pragma", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'none'; form-action 'none'; frame-ancestors 'none'")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(payloadBytes)
			s.fetchOnce.Do(func() { close(s.fetchedCh) })
		}
	})
	mux.HandleFunc("/favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	s.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       15 * time.Second,
	}
	go func() {
		_ = s.srv.Serve(ln)
	}()
	return s, nil
}

func (s *ephemeralQRServer) WaitFetched(ctx context.Context, timeout, grace time.Duration) bool {
	if s == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.fetchedCh:
		if grace > 0 {
			gTimer := time.NewTimer(grace)
			defer gTimer.Stop()
			select {
			case <-gTimer.C:
			case <-ctx.Done():
			}
		}
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *ephemeralQRServer) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
		defer cancel()
		if err := s.srv.Shutdown(ctx); err != nil {
			_ = s.srv.Close()
		}
		_ = s.ln.Close()
	})
}

type qrDisplayMode int

const (
	qrModeAuto qrDisplayMode = iota
	qrModeBrowser
	qrModeTerm
	qrModeNone
)

type qrPresentationOptions struct {
	Out            io.Writer
	ErrOut         io.Writer
	Mode           qrDisplayMode
	Payload        string
	Title          string
	Subtitle       string
	HighlightLabel string
	HighlightValue string
	DisplayLink    string
	TermIntro      string
	ReserveRows    int
	KeepAlive      bool
	Ctx            context.Context

	// Test hooks (optional; nil uses production defaults).
	detectTermSizeFn func() (int, int, bool)
	hasDesktopEnvFn  func() bool
	openBrowserFn    func(string) error
	fetchTimeout     time.Duration
	fetchGrace       time.Duration
}

// presentPairingQR renders the pairing/auth QR code adaptively:
//   - If the terminal is large enough (or --term-qr is forced), it prints the compact
//     half-block QR in the terminal.
//   - If the terminal is too small on a local desktop (or --browser-qr is forced),
//     it serves a crisp pure-memory SVG QR page on 127.0.0.1 and opens it in the browser.
//   - If the terminal is too narrow in a headless/SSH session, it avoids dumping broken
//     wrapped half-blocks and prints actionable instructions.
//
// Callers should always defer the returned cleanup function.
func presentPairingQR(opts qrPresentationOptions) func() {
	noop := func() {}
	if opts.Mode == qrModeNone || strings.TrimSpace(opts.Payload) == "" {
		return noop
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	errOut := opts.ErrOut
	if errOut == nil {
		errOut = os.Stderr
	}
	reserveRows := opts.ReserveRows
	if reserveRows <= 0 {
		reserveRows = 4
	}
	detectFn := opts.detectTermSizeFn
	if detectFn == nil {
		detectFn = detectTerminalSize
	}
	desktopFn := opts.hasDesktopEnvFn
	if desktopFn == nil {
		desktopFn = hasDesktopBrowserEnv
	}
	openFn := opts.openBrowserFn
	if openFn == nil {
		openFn = openURLInDefaultBrowser
	}
	fetchTimeout := opts.fetchTimeout
	if fetchTimeout <= 0 {
		fetchTimeout = 8 * time.Second
	}
	fetchGrace := opts.fetchGrace
	if fetchGrace == 0 {
		fetchGrace = 1500 * time.Millisecond
	}

	rendered, grid, qrCols, qrRows, err := renderTerminalQRInfo(opts.Payload)
	if err != nil {
		fmt.Fprintf(errOut, "[提示] 终端二维码渲染失败（%v），请直接复制上方链接或添加 --no-qr。\n", err)
		return noop
	}

	termCols, termRows, termOK := detectFn()
	overflow := termOK && !qrFitsTerminal(qrCols, qrRows, termCols, termRows, reserveRows)

	wantBrowser := opts.Mode == qrModeBrowser || (opts.Mode == qrModeAuto && overflow && desktopFn())
	if wantBrowser {
		htmlDoc := renderBrowserQRHTML(grid, browserQRPageOptions{
			Title:          opts.Title,
			Subtitle:       opts.Subtitle,
			HighlightLabel: opts.HighlightLabel,
			HighlightValue: opts.HighlightValue,
			DisplayLink:    opts.DisplayLink,
		})
		srv, serr := startEphemeralQRServer(htmlDoc)
		if serr == nil {
			if oerr := openFn(srv.URL); oerr == nil {
				if overflow && opts.Mode == qrModeAuto {
					fmt.Fprintf(out, "\n[小屏自适应] 当前终端窗口（%d 列 × %d 行）不足以一屏完整显示二维码（需 %d 列 × %d 行），已在浏览器打开高清二维码。\n",
						termCols, termRows, qrCols, qrRows)
				} else {
					fmt.Fprintln(out, "\n[浏览器二维码] 已在默认浏览器打开高清二维码页面。")
				}
				if opts.KeepAlive {
					fmt.Fprintf(out, "  二维码页面: %s（等待完成后自动关闭；如需终端显示可追加 --term-qr）\n", srv.URL)
					return srv.Close
				}
				fmt.Fprintln(out, "  正在等待浏览器加载二维码页面（加载完成后即可直接扫码；如需终端显示可追加 --term-qr）...")
				if srv.WaitFetched(opts.Ctx, fetchTimeout, fetchGrace) {
					srv.Close()
					return noop
				}
				srv.Close()
				fmt.Fprintln(errOut, "[提示] 浏览器未能及时加载临时二维码页面，已自动回退到终端显示。")
			} else {
				srv.Close()
				fmt.Fprintf(errOut, "[提示] 自动打开浏览器二维码失败（%v），已回退到终端显示。\n", oerr)
			}
		} else {
			fmt.Fprintf(errOut, "[提示] 启动临时浏览器二维码服务失败（%v），已回退到终端显示。\n", serr)
		}
	}

	if opts.Mode != qrModeTerm && termOK && qrCols > termCols {
		fmt.Fprintf(out, "\n[提示] 当前终端宽度不足（需要 %d 列，当前 %d 列），终端二维码会自动换行导致无法扫描。\n", qrCols, termCols)
		fmt.Fprintln(out, "       请拉宽终端窗口、按 Ctrl+- 缩小字体，或直接复制上方配对链接粘贴到 App（本地桌面可用 --browser-qr，强制终端显示可用 --term-qr）。")
		return noop
	}

	if strings.TrimSpace(opts.TermIntro) != "" {
		fmt.Fprintln(out)
		fmt.Fprintln(out, opts.TermIntro)
	} else {
		fmt.Fprintln(out)
	}
	fmt.Fprint(out, rendered)
	if overflow && opts.Mode != qrModeTerm {
		fmt.Fprintf(out, "提示：当前终端高度仅 %d 行（二维码 %d 行），如显示不全请按 Ctrl+- 缩小字体或最大化窗口，也可加 --browser-qr 在浏览器扫码。\n", termRows, qrRows)
	}
	return noop
}
