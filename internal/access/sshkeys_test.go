package access

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/taltest"
)

func line(t *testing.T, public any) (string, ssh.PublicKey) {
	t.Helper()
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(key)), key
}

func newKey(t *testing.T) (string, ssh.PublicKey) {
	t.Helper()
	text, signer := newSigner(t)
	return text, signer.PublicKey()
}

func newSigner(t *testing.T) (string, ssh.Signer) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromSigner(private)
	if err != nil {
		t.Fatal(err)
	}
	return string(ssh.MarshalAuthorizedKey(signer.PublicKey())), signer
}

// prove is the proof of the account that registers the key.
func (e *env) prove(c *Caller, signer ssh.Signer) string {
	e.t.Helper()
	name := get(e, func(tx *sql.Tx) (string, error) { return AccountName(ctx, tx, c.Principal) })
	return taltest.SSHSign(e.t, signer, KeyNamespace, KeyProofMessage(name, Host))
}

// wire makes the line of a key from its parts; Go cannot make security keys.
func wire(kind string, parts ...[]byte) string {
	b := ssh.Marshal(struct{ Name string }{kind})
	for _, p := range parts {
		b = append(b, ssh.Marshal(struct{ B []byte }{p})...)
	}
	return kind + " " + base64.StdEncoding.EncodeToString(b) + "\n"
}

func TestPublicKeys(t *testing.T) {
	ed, edKey := newKey(t)
	edPublic := edKey.(ssh.CryptoPublicKey).CryptoPublicKey().(ed25519.PublicKey)
	ecLine := func(curve elliptic.Curve) (string, *ecdsa.PublicKey) {
		k, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		s, _ := line(t, &k.PublicKey)
		return s, &k.PublicKey
	}
	p256, ecKey := ecLine(elliptic.P256())
	p384, _ := ecLine(elliptic.P384())
	point, err := ecKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	rsaLine := func(bits int) string {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		s, _ := line(t, &k.PublicKey)
		return s
	}
	cert := &ssh.Certificate{Key: edKey, CertType: ssh.UserCert, ValidPrincipals: []string{"ana"}, ValidBefore: ssh.CertTimeInfinity}
	signer, err := ssh.NewSignerFromSigner(ed25519.NewKeyFromSeed(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cert.SignCert(rand.Reader, signer); err != nil {
		t.Fatal(err)
	}

	for name, text := range map[string]string{
		"ed25519":                  ed,
		"with a comment":           strings.TrimSpace(ed) + " ana@laptop\n",
		"ecdsa p256":               p256,
		"security key ed25519":     wire(ssh.KeyAlgoSKED25519, edPublic, []byte("ssh:")),
		"security key ecdsa":       wire(ssh.KeyAlgoSKECDSA256, []byte("nistp256"), point, []byte("ssh:")),
		"rsa of 3072 bits":         rsaLine(3072),
		"a line end of Windows":    strings.TrimSpace(ed) + "\r\n",
		"a space before the start": "  " + ed,
	} {
		if _, err := parsePublicKey(text); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, text := range map[string]string{
		"empty":                  "",
		"not a key":              "hello",
		"rsa of 2048 bits":       rsaLine(2048),
		"ecdsa p384":             p384,
		"a certificate":          string(ssh.MarshalAuthorizedKey(cert)),
		"options":                `command="sh" ` + ed,
		"an option without text": "no-pty " + ed,
		"two keys":               ed + p256,
		"a line before":          "junk\n" + ed,
		"too long":               strings.TrimSpace(ed) + " " + strings.Repeat("c", maxKeyText),
		"a private key":          "-----BEGIN OPENSSH PRIVATE KEY-----",
	} {
		if _, err := parsePublicKey(text); !errors.Is(err, format.ErrInvalid) {
			t.Errorf("%s: got %v, want invalid", name, err)
		}
	}
}

func (e *env) addKey(c *Caller, scope []ScopeItem) (SSHKeyAdded, ssh.PublicKey) {
	e.t.Helper()
	text, signer := newSigner(e.t)
	in := SSHKeyAddInput{PublicKey: text, Scope: scope, Label: "laptop", Seconds: 3600 * 24, Proof: e.prove(c, signer)}
	added := get(e, func(tx *sql.Tx) (SSHKeyAdded, error) { return SSHKeyAdd(ctx, tx, c, in) })
	return added, signer.PublicKey()
}

func (e *env) byKey(key ssh.PublicKey) (c *Caller, err error) {
	err = e.do(func(tx *sql.Tx) error {
		c, err = Resolve(ctx, tx, Credential{Fingerprint: Fingerprint(key)}, "git_ssh")
		return err
	})
	return
}

func (e *env) connect(key ssh.PublicKey) *Caller {
	e.t.Helper()
	c, err := e.byKey(key)
	if err != nil {
		var r *Refused
		errors.As(err, &r)
		e.t.Fatal(err, r)
	}
	return c
}

func (e *env) deadKey(what string, key ssh.PublicKey) {
	e.t.Helper()
	if _, err := e.byKey(key); !errors.Is(err, ErrToken) {
		e.t.Errorf("%s: got %v, want token is not valid", what, err)
	}
}

func (e *env) lfs(c *Caller, repo string, write bool) NewToken {
	e.t.Helper()
	return get(e, func(tx *sql.Tx) (NewToken, error) { return KeyToken(ctx, tx, c, repo, write) })
}

// access.md, test 3, the part of SSH keys and git-lfs.
func TestSSHKeyChain(t *testing.T) {
	eachDB(t, func(e *env) {
		e.account("person", "ana")
		shop := e.repo("ana", "shop", "private", nil)
		login := e.login("ana")
		ana := e.caller(login)
		added, key := e.addKey(ana, nil)
		if added.Fingerprint != ssh.FingerprintSHA256(key) {
			t.Error(added.Fingerprint)
		}

		c := e.connect(key)
		if c.KeyID != added.ID || c.TokenID != none || c.Principal != ana.Principal || c.For != ana.Principal ||
			c.Credentials || c.Label != "laptop" || len(c.Layers) != 0 || c.Via != "git_ssh" {
			t.Errorf("%+v", c)
		}
		get(e, func(tx *sql.Tx) (*Caller, error) { return Resolve(ctx, tx, Credential{KeyID: added.ID}, "") })
		if e.may(c, "write", "", "", shop) != Yes {
			t.Error("the key cannot write")
		}

		made := e.lfs(c, "ana/shop", true)
		if d := time.Until(made.Expires); d > time.Hour || d < 59*time.Minute || made.Account != "ana" {
			t.Errorf("%+v", made)
		}
		lfs := e.caller(made.Token)
		if lfs.Credentials || e.may(lfs, "write", "", "", shop) != Yes || e.may(lfs, "land", "refs/heads/main", "", shop) != NoScope {
			t.Errorf("the git-lfs token: %+v", lfs)
		}
		reading := e.caller(e.lfs(c, "ana/shop", false).Token)
		if e.may(reading, "read", "", "", shop) != Yes || e.may(reading, "write", "", "", shop) != NoScope {
			t.Error("the git-lfs token to download")
		}
		other := e.repo("ana", "other", "private", nil)
		if e.may(lfs, "read", "", "", other) != NoScope {
			t.Error("the git-lfs token reaches another repository")
		}
		// A token made from it stops with it and cannot do more.
		child := e.create(lfs, TokenCreateInput{}).Token
		if cc := e.caller(child); cc.Credentials || e.may(cc, "read", "", "", other) != NoScope {
			t.Error("a child of the git-lfs token does more")
		}

		// logout ends the login token only: the key and the git-lfs token go on.
		get(e, func(tx *sql.Tx) (int64, error) {
			return TokenRevoke(ctx, tx, ana, TokenRevokeInput{TokenID: ana.TokenID, OnlyThis: true})
		})
		e.dead("after logout", login)
		e.connect(key)
		e.caller(made.Token)
		e.exec(`UPDATE tokens SET expires_at = 1 WHERE token_id = $1`, ana.TokenID[:])
		e.connect(key) // not bound to the expiry of the token

		e.exec(`UPDATE principals SET disabled_at = 1 WHERE name = 'ana'`)
		e.deadKey("the owner is disabled", key)
		e.dead("the owner is disabled", made.Token)
		e.exec(`UPDATE principals SET disabled_at = NULL WHERE name = 'ana'`)

		e.exec(`UPDATE ssh_keys SET expires_at = 1`)
		e.deadKey("expired", key)
		get(e, func(tx *sql.Tx) (*Caller, error) {
			return Resolve(ctx, tx, Credential{KeyID: added.ID, NoExpiry: true}, "")
		})
		e.exec(`UPDATE ssh_keys SET expires_at = $1`, time.Now().Add(time.Hour).UnixMicro())

		boss := e.caller(e.login("ana"))
		get(e, func(tx *sql.Tx) (int64, error) {
			return TokenRevoke(ctx, tx, boss, TokenRevokeInput{TokenID: ana.TokenID})
		})
		e.deadKey("the token that registered it is revoked", key)
		e.dead("the token that registered the key is revoked", made.Token)
		e.dead("a child of the git-lfs token", child)

		_, key = e.addKey(boss, nil)
		c = e.connect(key)
		made = e.lfs(c, "ana/shop", false)
		revoked := get(e, func(tx *sql.Tx) (SSHKey, error) {
			return SSHKeyRevoke(ctx, tx, boss, SSHKeyRevokeInput{KeyID: c.KeyID})
		})
		if revoked.Revoked == nil {
			t.Errorf("%+v", revoked)
		}
		e.deadKey("revoked", key)
		e.dead("the key of the git-lfs token is revoked", made.Token)
		e.deadKey("a fingerprint of no key", func() ssh.PublicKey { _, k := newKey(t); return k }())

		// The job expire deletes rows; a row that is named and missing refuses.
		_, key = e.addKey(boss, nil)
		made = e.lfs(e.connect(key), "ana/shop", false)
		e.exec(`DELETE FROM ssh_keys WHERE fingerprint = $1`, Fingerprint(key))
		e.dead("the row of the key is gone", made.Token)
		_, key = e.addKey(boss, nil)
		e.exec(`UPDATE ssh_keys SET token_id = $1 WHERE fingerprint = $2`, make([]byte, 16), Fingerprint(key))
		e.deadKey("the row of the token is gone", key)

		get(e, func(tx *sql.Tx) (struct{}, error) { return struct{}{}, TouchKey(ctx, tx, c.KeyID) })
	})
}

// The scope of the key and that of the token that registered it both count.
func TestSSHKeyScope(t *testing.T) {
	eachDB(t, func(e *env) {
		e.account("person", "ana")
		shop := e.repo("ana", "shop", "private", nil)
		e.repo("ana", "other", "private", nil)
		login := e.caller(e.login("ana"))
		registrar := e.caller(e.create(login, TokenCreateInput{Seconds: 600, Scope: []ScopeItem{
			{In: []string{"ana/shop"}, Rights: []string{"write", "credentials"}}}}).Token)

		_, wide := e.addKey(registrar, nil)
		if c := e.connect(wide); e.may(c, "write", "", "", shop) != Yes || e.may(c, "land", "refs/heads/main", "", shop) != NoScope {
			t.Error("a key is as narrow as its token")
		}
		_, narrow := e.addKey(registrar, []ScopeItem{item("ana/shop", "read")})
		c := e.connect(narrow)
		if e.may(c, "read", "", "", shop) != Yes || e.may(c, "write", "", "", shop) != NoScope {
			t.Error("a key with read only")
		}
		e.refused("upload with a key that only reads", ErrDenied, func(tx *sql.Tx) error {
			_, err := KeyToken(ctx, tx, c, "ana/shop", true)
			return err
		})
		e.refused("a repository out of the scope", ErrNotFound, func(tx *sql.Tx) error {
			_, err := KeyToken(ctx, tx, c, "ana/other", false)
			return err
		})
		e.refused("a repository that is not there", ErrNotFound, func(tx *sql.Tx) error {
			_, err := KeyToken(ctx, tx, c, "ana/none", false)
			return err
		})
		e.refused("git-lfs for a token", ErrDenied, func(tx *sql.Tx) error {
			_, err := KeyToken(ctx, tx, login, "ana/shop", false)
			return err
		})
		// An agent's key counts the rights of its owner, within its scope.
		agent := e.caller(e.create(login, TokenCreateInput{For: "ana.claude",
			Scope: []ScopeItem{item("ana/shop", "read", "credentials")}}).Token)
		_, key := e.addKey(agent, nil)
		if c := e.connect(key); c.Principal != agent.Principal || c.For != login.Principal || e.may(c, "write", "", "", shop) != NoScope {
			t.Errorf("%+v", c)
		}
	})
}

// Who may add, list and revoke keys.
func TestSSHKeyOperations(t *testing.T) {
	eachDB(t, func(e *env) {
		e.account("person", "ana")
		e.account("person", "bob")
		ana, bob := e.caller(e.login("ana")), e.caller(e.login("bob"))
		text, signer := newSigner(t)
		key := signer.PublicKey()
		good := SSHKeyAddInput{PublicKey: text, Label: "laptop", Seconds: 366 * 24 * 3600, Proof: e.prove(ana, signer)}
		add := func(what string, kind error, c *Caller, in SSHKeyAddInput) {
			t.Helper()
			e.refused(what, kind, func(tx *sql.Tx) error { _, err := SSHKeyAdd(ctx, tx, c, in); return err })
		}

		// The 10 minutes of credentials.
		old := e.login("ana")
		id := e.caller(old).TokenID
		e.exec(`UPDATE tokens SET created_at = $1 WHERE token_id = $2`, time.Now().Add(-11*time.Minute).UnixMicro(), id[:])
		add("in minute 11", ErrDenied, e.caller(old), good)
		add("without credentials in the list", ErrDenied,
			e.caller(e.create(ana, TokenCreateInput{Scope: []ScopeItem{item("*", "write")}}).Token), good)
		add("anonymous", ErrDenied, &Caller{Anonymous: true}, good)
		add("nil", ErrDenied, nil, good)
		bad := good
		for _, seconds := range []int64{0, -1, 366*24*3600 + 1, 1 << 62} {
			bad.Seconds = seconds
			add("seconds", format.ErrInvalid, ana, bad)
		}
		bad = good
		bad.Label = "a\nb"
		add("label", format.ErrInvalid, ana, bad)
		bad = good
		bad.PublicKey = "no-pty " + text
		add("options", format.ErrInvalid, ana, bad)
		bad = good
		bad.Scope = []ScopeItem{item("*", "everything")}
		add("scope", format.ErrInvalid, ana, bad)

		// The proof is by this key, of this account and for this purpose.
		_, other2 := newSigner(t)
		for what, proof := range map[string]string{
			"no proof":        "",
			"by another key":  e.prove(ana, other2),
			"of another":      e.prove(bob, signer),
			"another message": taltest.SSHSign(t, signer, KeyNamespace, KeyProofMessage("ana", "elsewhere.example")),
			"of a commit":     taltest.SSHSign(t, signer, "git", KeyProofMessage("ana", Host)),
			"not a signature": "-----BEGIN SSH SIGNATURE-----\nU1NIU0lHAAAAAQ==\n-----END SSH SIGNATURE-----\n",
		} {
			bad = good
			bad.Proof = proof
			add(what, format.ErrInvalid, ana, bad)
		}
		added := get(e, func(tx *sql.Tx) (SSHKeyAdded, error) { return SSHKeyAdd(ctx, tx, ana, good) })
		add("twice", ErrConflict, ana, good)
		theirs := good
		theirs.Proof = e.prove(bob, signer)
		add("of another account", ErrConflict, bob, theirs)
		c := e.connect(key)
		add("with a key", ErrDenied, c, good)

		list := func(c *Caller, principal string) []SSHKey {
			t.Helper()
			return get(e, func(tx *sql.Tx) ([]SSHKey, error) {
				return SSHKeyList(ctx, tx, c, SSHKeyListInput{Principal: principal})
			})
		}
		rows := list(ana, "")
		if len(rows) != 1 || rows[0].ID != added.ID || rows[0].Account != "ana" || rows[0].Fingerprint != added.Fingerprint ||
			rows[0].TokenID != ana.TokenID || string(rows[0].Scope) != "null" || rows[0].Label != "laptop" || rows[0].Revoked != nil {
			t.Errorf("%+v", rows)
		}
		if len(list(bob, "")) != 0 || len(list(e.root, "ana")) != 1 || len(list(ana, "ana")) != 1 {
			t.Error("the lists")
		}
		e.refused("the keys of another", ErrDenied, func(tx *sql.Tx) error {
			_, err := SSHKeyList(ctx, tx, bob, SSHKeyListInput{Principal: "ana"})
			return err
		})
		revoke := func(c *Caller, id format.RowID) func(tx *sql.Tx) error {
			return func(tx *sql.Tx) error { _, err := SSHKeyRevoke(ctx, tx, c, SSHKeyRevokeInput{KeyID: id}); return err }
		}
		other := e.refused("the key of another", ErrNotFound, revoke(bob, added.ID))
		if missing := e.refused("no key", ErrNotFound, revoke(bob, format.RowID{1})); missing != other {
			t.Error(other, missing)
		}
		e.connect(key)
		e.must(revoke(e.root, added.ID))
		e.must(revoke(ana, added.ID)) // again
		add("a revoked key again", ErrConflict, ana, good)

		operations := get(e, func(tx *sql.Tx) ([]string, error) {
			return query(ctx, tx, func(r *sql.Rows) (s string, err error) { err = r.Scan(&s); return },
				`SELECT operation FROM access_changes WHERE operation LIKE 'ssh%' ORDER BY created_at`)
		})
		if !slices.Equal(operations, []string{"ssh_key_add", "ssh_key_revoke", "ssh_key_revoke"}) {
			t.Error(operations)
		}
		var stored []byte
		e.must(func(tx *sql.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT public_key FROM ssh_keys`).Scan(&stored)
		})
		if !bytes.Equal(stored, key.Marshal()) {
			t.Error("public_key is not the wire form")
		}
	})
}

func TestPushCommitters(t *testing.T) {
	eachDB(t, func(e *env) {
		e.account("person", "ana")
		e.account("person", "bob")
		e.account("service", "runner")
		shop := e.repo("ana", "shop", "private", nil)
		setEmail := func(who, email string) {
			get(e, func(tx *sql.Tx) ([]Email, error) {
				return EmailSet(ctx, tx, e.root, EmailSetInput{Principal: who, Email: email})
			})
		}
		setEmail("ana", "Ana@Example.com")
		setEmail("bob", "bob@example.com")
		e.grant("runner", "ana/shop", "write", "")
		rule := func(c *Caller) func(string) bool {
			t.Helper()
			return get(e, func(tx *sql.Tx) (func(string) bool, error) { return PushCommitters(ctx, tx, c, shop) })
		}
		check := func(who string, c *Caller, allowed, refused []string) {
			t.Helper()
			f := rule(c)
			for _, a := range allowed {
				if !f(a) {
					t.Errorf("%s: %q is refused", who, a)
				}
			}
			for _, a := range refused {
				if f(a) {
					t.Errorf("%s: %q is allowed", who, a)
				}
			}
		}
		ana := e.caller(e.login("ana"))
		agent := e.caller(e.create(ana, TokenCreateInput{For: "ana.claude",
			Scope: []ScopeItem{item("ana/shop", "write")}}).Token)

		// ana is admin of her repository, so she has push_others.
		check("an admin", ana, []string{"bob@example.com", "x@y"}, nil)
		// A scope without push_others leaves only the own addresses.
		check("an agent", agent,
			[]string{"ana@example.com", "ANA@EXAMPLE.COM", "ana@users.tal.example", "ana.claude@users.tal.example"},
			[]string{"bob@example.com", "bob@users.tal.example", "", "ana@example.com ", "ana@users.tal.example.evil"})
		runner := e.caller(e.create(e.root, TokenCreateInput{For: "runner", Seconds: 600}).Token)
		check("a service", runner, []string{"runner@users.tal.example"}, []string{"ana@example.com"})
		check("nil", nil, nil, []string{"ana@example.com"})
		check("anonymous", &Caller{Anonymous: true}, nil, []string{"ana@example.com"})
		e.grant("runner", "ana/shop", "push_others", "")
		check("with push_others", runner, []string{"ana@example.com"}, nil)
	})
}
