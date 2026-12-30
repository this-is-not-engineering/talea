package internalpb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const source = "../../talea/internal/v1/internal.proto"

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDesignCopy(t *testing.T) {
	if !bytes.Equal(read(t, source), read(t, "../../docs/design/internal.proto")) {
		t.Error("docs/design/internal.proto and the source differ")
	}
}

// Without the network: the source is the one that the code was generated from.
func TestGeneratedFromSource(t *testing.T) {
	sum := sha256.Sum256(read(t, source))
	if hex.EncodeToString(sum[:]) != strings.TrimSpace(string(read(t, "proto.sha256"))) {
		t.Error(`internal.proto changed: run "go generate ./internal/internalpb"`)
	}
}

// buf and its plugins come over the network, at the versions of doc.go and
// buf.gen.yaml.
func TestGeneratedCode(t *testing.T) {
	if os.Getenv("TAL_TEST_FULL") == "" {
		t.Skip("set TAL_TEST_FULL=1")
	}
	out := t.TempDir()
	cmd := exec.Command("go", "run", "github.com/bufbuild/buf/cmd/buf@v1.76.0", "generate", "-o", out)
	cmd.Dir = "../.."
	if text, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	made, err := filepath.Glob(filepath.Join(out, "internal", "internalpb", "*.go"))
	if err != nil || len(made) != 2 {
		t.Fatal("generated:", made, err)
	}
	for _, path := range made {
		if !bytes.Equal(read(t, path), read(t, filepath.Base(path))) {
			t.Error(filepath.Base(path), "is not what the source gives")
		}
	}
}
