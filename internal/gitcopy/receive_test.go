package gitcopy

import (
	"bytes"
	"strings"
	"testing"
)

// What a client sends before git reads it is not trusted.
func TestReadCommands(t *testing.T) {
	zero, one := strings.Repeat("0", 40), strings.Repeat("1", 40)
	line := pkt(zero + " " + one + " refs/heads/x\x00 report-status side-band-64k\n")
	head, req, err := readCommands(strings.NewReader(pkt("shallow "+one+"\n")+line+"0000PACK"), maxCommandBytes)
	if err != nil || !req.shallow || len(req.commands) != 1 || req.commands[0] != (pushCommand{"refs/heads/x", zero, one}) ||
		!req.sends() || !strings.HasSuffix(string(head), "0000") {
		t.Fatal(err, req, string(head))
	}
	for name, in := range map[string]string{
		"nothing": "", "no flush": line, "no length": "zzzz", "too short": "0003", "empty packet": "0004",
		"too long a packet": "ffff" + strings.Repeat("a", 65531), "cut": "0100abc", "no command": pkt("hello\n") + "0000",
		"short id": pkt("abc "+one+" refs/heads/x\n") + "0000", "upper case": pkt(zero+" "+strings.Repeat("A", 40)+" refs/heads/x\n") + "0000",
	} {
		if _, _, err := readCommands(strings.NewReader(in), maxCommandBytes); err == nil {
			t.Error(name, "was read")
		}
	}
	if _, _, err := readCommands(strings.NewReader(line+line+"0000"), len(line)+1); err == nil {
		t.Error("over the limit was read")
	}
	if got := refusedReport(req, "no"); !bytes.Contains(got, []byte("\x01000eunpack no\n")) || !bytes.HasSuffix(got, []byte("00000000")) {
		t.Errorf("report with a side band: %q", got)
	}
	if got := refusedReport(pushRequest{}, "no"); string(got) != pkt("ERR no\n") {
		t.Errorf("report without commands: %q", got)
	}
}

func FuzzReadCommands(f *testing.F) {
	line := pkt(strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) + " refs/heads/x\x00 report-status\n")
	f.Add([]byte(line + "0000PACK"))
	f.Add([]byte("0004"))
	f.Add([]byte("fff0"))
	f.Fuzz(func(t *testing.T, in []byte) {
		head, req, err := readCommands(bytes.NewReader(in), 1<<16)
		if err == nil && (!bytes.HasPrefix(in, head) || len(head) > 1<<16+4) {
			t.Fatalf("%q: read %d bytes that are not the start of the input", in, len(head))
		}
		refusedReport(req, "no")
	})
}
