package main

import (
	"strings"

	"rsc.io/qr"
)

const qrQuietZone = 2

// qrModules encodes text as a QR code, one string per row.
func qrModules(text string) ([]string, error) {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return nil, err
	}
	size := code.Size + 2*qrQuietZone
	rows := make([]string, size)
	for y := range size {
		var row strings.Builder
		for x := range size {
			cx, cy := x-qrQuietZone, y-qrQuietZone
			if cx >= 0 && cy >= 0 && cx < code.Size && cy < code.Size && code.Black(cx, cy) {
				row.WriteByte('1')
			} else {
				row.WriteByte('0')
			}
		}
		rows[y] = row.String()
	}
	return rows, nil
}

// renderQR draws two module rows per text line with half blocks, in explicit dark-on-light
// colours so the code scans whatever the terminal theme.
func renderQR(modules []string) []string {
	var lines []string
	for y := 0; y < len(modules); y += 2 {
		var line strings.Builder
		line.WriteString("\x1b[30;47m")
		for x := range len(modules[y]) {
			top := modules[y][x] == '1'
			bottom := y+1 < len(modules) && modules[y+1][x] == '1'
			switch {
			case top && bottom:
				line.WriteString("█")
			case top:
				line.WriteString("▀")
			case bottom:
				line.WriteString("▄")
			default:
				line.WriteString(" ")
			}
		}
		line.WriteString("\x1b[0m")
		lines = append(lines, line.String())
	}
	return lines
}
