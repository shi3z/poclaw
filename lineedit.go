package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// lineReader is a tiny readline: arrow-key history (↑/↓), cursor movement
// (←/→, Ctrl-A/E, Home/End), Backspace/Delete, and UTF-8 input. It enters raw
// terminal mode only while reading a line, so normal/streamed output is
// unaffected. On a non-tty (pipe) it falls back to plain line-buffered reads.
type lineReader struct {
	hist     []string
	histPath string
	bufr     *bufio.Reader
}

func newLineReader() *lineReader {
	home, _ := os.UserHomeDir()
	lr := &lineReader{
		histPath: filepath.Join(home, ".poclaw", "history"),
		bufr:     bufio.NewReader(os.Stdin),
	}
	if b, err := os.ReadFile(lr.histPath); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(line) != "" {
				lr.hist = append(lr.hist, line)
			}
		}
	}
	return lr
}

func (lr *lineReader) remember(line string) {
	if line == "" || (len(lr.hist) > 0 && lr.hist[len(lr.hist)-1] == line) {
		return
	}
	lr.hist = append(lr.hist, line)
	if f, err := os.OpenFile(lr.histPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		fmt.Fprintln(f, line)
		f.Close()
	}
}

// ReadLine prints prompt and returns the entered line. ok=false means EOF/quit.
func (lr *lineReader) ReadLine(prompt string) (string, bool) {
	restore, err := makeRaw(os.Stdin.Fd())
	if err != nil {
		// fallback: plain line-buffered input (pipes, non-tty)
		fmt.Print(prompt)
		line, rerr := lr.bufr.ReadString('\n')
		if rerr != nil {
			if line == "" {
				return "", false
			}
		}
		return strings.TrimRight(line, "\r\n"), rerr == nil || line != ""
	}
	defer restore()

	var buf []rune
	pos := 0
	histIdx := len(lr.hist) // == len means "current new line"
	saved := ""

	readByte := func() (byte, bool) {
		b := make([]byte, 1)
		n, e := os.Stdin.Read(b)
		if n == 0 || e != nil {
			return 0, false
		}
		return b[0], true
	}
	redraw := func() {
		out := "\r\x1b[K" + prompt + string(buf)
		if d := len(buf) - pos; d > 0 {
			out += fmt.Sprintf("\x1b[%dD", d)
		}
		os.Stdout.WriteString(out)
	}
	setLine := func(s string) {
		buf = []rune(s)
		pos = len(buf)
		redraw()
	}

	os.Stdout.WriteString(prompt)
	for {
		c, ok := readByte()
		if !ok {
			os.Stdout.WriteString("\r\n")
			return "", false
		}
		switch {
		case c == 13 || c == 10: // Enter
			os.Stdout.WriteString("\r\n")
			line := string(buf)
			lr.remember(line)
			return line, true
		case c == 3: // Ctrl-C: cancel line
			os.Stdout.WriteString("^C\r\n")
			return "", true
		case c == 4: // Ctrl-D
			if len(buf) == 0 {
				os.Stdout.WriteString("\r\n")
				return "", false
			}
		case c == 127 || c == 8: // Backspace
			if pos > 0 {
				buf = append(buf[:pos-1], buf[pos:]...)
				pos--
				redraw()
			}
		case c == 1: // Ctrl-A
			pos = 0
			redraw()
		case c == 5: // Ctrl-E
			pos = len(buf)
			redraw()
		case c == 27: // ESC sequence
			c1, ok1 := readByte()
			if !ok1 {
				continue
			}
			if c1 != '[' && c1 != 'O' {
				continue
			}
			c2, ok2 := readByte()
			if !ok2 {
				continue
			}
			switch c2 {
			case 'A': // up
				if histIdx > 0 {
					if histIdx == len(lr.hist) {
						saved = string(buf)
					}
					histIdx--
					setLine(lr.hist[histIdx])
				}
			case 'B': // down
				if histIdx < len(lr.hist) {
					histIdx++
					if histIdx == len(lr.hist) {
						setLine(saved)
					} else {
						setLine(lr.hist[histIdx])
					}
				}
			case 'C': // right
				if pos < len(buf) {
					pos++
					redraw()
				}
			case 'D': // left
				if pos > 0 {
					pos--
					redraw()
				}
			case 'H':
				pos = 0
				redraw()
			case 'F':
				pos = len(buf)
				redraw()
			case '3': // Delete: ESC [ 3 ~
				readByte() // consume '~'
				if pos < len(buf) {
					buf = append(buf[:pos], buf[pos+1:]...)
					redraw()
				}
			}
		default:
			if c < 32 {
				continue // ignore other control chars
			}
			r := decodeRune(c, readByte)
			buf = append(buf, 0)
			copy(buf[pos+1:], buf[pos:])
			buf[pos] = r
			pos++
			redraw()
		}
	}
}

// selectFromList shows an arrow-key selectable list (with a scrolling window for
// small screens) and returns the chosen item. ok=false on cancel. On a non-tty it
// just prints the list and returns ("", false).
func selectFromList(title string, items []string, current string) (string, bool) {
	if len(items) == 0 {
		return "", false
	}
	restore, err := makeRaw(os.Stdin.Fd())
	if err != nil {
		fmt.Printf("%s%s%s\n", dim, title, rst)
		for _, it := range items {
			mark := "  "
			if it == current {
				mark = "* "
			}
			fmt.Println(mark + it)
		}
		return "", false
	}
	defer restore()

	readByte := func() (byte, bool) {
		b := make([]byte, 1)
		n, e := os.Stdin.Read(b)
		if n == 0 || e != nil {
			return 0, false
		}
		return b[0], true
	}
	sel := 0
	for i, it := range items {
		if it == current {
			sel = i
		}
	}
	rows := len(items)
	if rows > 12 {
		rows = 12
	}
	top := 0
	adjust := func() {
		if sel < top {
			top = sel
		}
		if sel >= top+rows {
			top = sel - rows + 1
		}
	}
	adjust()
	fmt.Printf("%s%s  (↑↓ 選択 / Enter 決定 / q キャンセル)%s\r\n", dim, title, rst)
	drawn := false
	draw := func() {
		if drawn {
			fmt.Printf("\x1b[%dA", rows)
		}
		drawn = true
		for i := 0; i < rows; i++ {
			idx := top + i
			if idx == sel {
				fmt.Printf("\r\x1b[K%s❯ %s%s\r\n", cyan, items[idx], rst)
			} else {
				fmt.Printf("\r\x1b[K  %s\r\n", items[idx])
			}
		}
	}
	draw()
	for {
		c, ok := readByte()
		if !ok {
			return "", false
		}
		switch c {
		case 13, 10:
			return items[sel], true
		case 3, 'q':
			return "", false
		case 'k':
			if sel > 0 {
				sel--
				adjust()
				draw()
			}
		case 'j':
			if sel < len(items)-1 {
				sel++
				adjust()
				draw()
			}
		case 27:
			c1, ok1 := readByte()
			if !ok1 || (c1 != '[' && c1 != 'O') {
				continue
			}
			c2, _ := readByte()
			if c2 == 'A' && sel > 0 {
				sel--
				adjust()
				draw()
			} else if c2 == 'B' && sel < len(items)-1 {
				sel++
				adjust()
				draw()
			}
		}
	}
}

// decodeRune assembles a full UTF-8 rune given its first byte and a byte reader
// (needed because raw mode delivers multibyte input one byte at a time).
func decodeRune(first byte, next func() (byte, bool)) rune {
	if first < 0x80 {
		return rune(first)
	}
	var n int
	switch {
	case first&0xE0 == 0xC0:
		n = 1
	case first&0xF0 == 0xE0:
		n = 2
	case first&0xF8 == 0xF0:
		n = 3
	default:
		return utf8.RuneError
	}
	bytes := []byte{first}
	for i := 0; i < n; i++ {
		b, ok := next()
		if !ok {
			break
		}
		bytes = append(bytes, b)
	}
	r, _ := utf8.DecodeRune(bytes)
	return r
}
