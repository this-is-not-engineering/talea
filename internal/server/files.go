package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
)

// The files of data_dir: the lock, the key files and the name of the server
// (servers.md, "Inside data_dir").

// The key files, in keys/.
const (
	signingKey    = "signing_key"
	credentialKey = "credential_key"
	hostKey       = "ssh_host_ed25519_key"
)

// CheckOwner refuses a data directory of another account: a run as root would
// leave files that the service cannot open.
func CheckOwner(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if s, ok := info.Sys().(*syscall.Stat_t); ok && int(s.Uid) != os.Geteuid() {
		return fmt.Errorf("%s belongs to the account %d and this command runs as %d: run it as the owner", dir, s.Uid, os.Geteuid())
	}
	return nil
}

var errLocked = errors.New("another process holds the lock on the data directory")

// Lock takes data_dir/lock, so that two processes never share one directory. It
// waits, because a git program of the last server may still write. Close
// releases it, and so does the end of the process.
func Lock(dir string, wait time.Duration) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(wait); ; time.Sleep(50 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return f, nil
		case !errors.Is(err, syscall.EWOULDBLOCK):
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
		case time.Now().After(end):
			f.Close()
			return nil, fmt.Errorf("%w: %s", errLocked, dir)
		}
	}
}

func keyPath(dir, name string) string { return filepath.Join(dir, "keys", name) }

// readKey reads a key file that only its owner can read.
func readKey(dir, name string) ([]byte, error) {
	path := keyPath(dir, name)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the key file %s is missing: copy it from where you keep it, or run tal admin init", path)
	}
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("the key file %s has mode %04o: others can read it, set it to 0600", path, info.Mode().Perm())
	}
	return os.ReadFile(path)
}

// checkKeys reads all three key files and gives the one that signs.
func checkKeys(dir string) (ed25519.PrivateKey, error) {
	var signing ed25519.PrivateKey
	for _, name := range []string{signingKey, credentialKey, hostKey} {
		b, err := readKey(dir, name)
		if err != nil {
			return nil, err
		}
		if name != signingKey {
			continue
		}
		key, err := ssh.ParseRawPrivateKey(b)
		k, ok := key.(*ed25519.PrivateKey)
		if err != nil || !ok {
			return nil, fmt.Errorf("%s is not an Ed25519 key in the form of OpenSSH", keyPath(dir, name))
		}
		signing = *k
	}
	return signing, nil
}

func newKey(name string) ([]byte, error) {
	if name == credentialKey {
		b := make([]byte, 32)
		rand.Read(b)
		return b, nil
	}
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	block, err := ssh.MarshalPrivateKey(key, "talea "+name)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(block), nil
}

// writeFile puts a file of mode 0600 in place in one step, and on disk.
func writeFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "new-*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func writeKey(dir, name string) error {
	b, err := newKey(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "keys"), 0o700); err != nil {
		return err
	}
	return writeFile(keyPath(dir, name), b)
}
