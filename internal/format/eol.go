package format

import "bytes"

// ToStored returns the bytes git would store for a file with these attributes,
// as git check-attr reports them. parent is the old content, or nil.
func ToStored(a map[string]string, b, parent []byte) []byte {
	v := a["text"]
	switch v {
	case "set", "unset", "auto", "input":
	default:
		v = a["crlf"] // the older name; git still follows it
	}
	auto, on := v == "auto", v == "set" || v == "input" || a["eol"] == "lf" || a["eol"] == "crlf"
	if v == "unset" || !auto && !on {
		return b
	}
	s := gather(b)
	if s.crlf == 0 {
		return b
	}
	if auto {
		if p := gather(parent); s.binary() || (p.crlf > 0 && !p.binary()) {
			return b
		}
	}
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

type textStat struct{ nul, loneCR, crlf, printable, nonPrintable int }

// gather counts as convert.c of git does.
func gather(b []byte) (s textStat) {
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '\r':
			if i+1 < len(b) && b[i+1] == '\n' {
				s.crlf++
				i++
			} else {
				s.loneCR++
			}
		case c == '\n':
		case c == 127:
			s.nonPrintable++
		case c < 32 && c != '\b' && c != '\t' && c != '\x1b' && c != '\f':
			if c == 0 {
				s.nul++
			}
			s.nonPrintable++
		default:
			s.printable++
		}
	}
	// A final end-of-file mark of DOS does not count.
	if len(b) > 0 && b[len(b)-1] == '\x1a' {
		s.nonPrintable--
	}
	return s
}

func (s textStat) binary() bool {
	return s.loneCR > 0 || s.nul > 0 || s.printable>>7 < s.nonPrintable
}
