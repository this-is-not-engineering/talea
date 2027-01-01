// Package server runs one Talea server: the configuration, the lock on the data
// directory, start and stop, health, the listeners for HTTPS and SSH and the job loop.
// docs/design/servers.md is the specification.
package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// DefaultConfig is the file that the commands read without --config.
const DefaultConfig = "/etc/talea/tal.json"

// Config is the configuration file (servers.md, "Configuration").
type Config struct {
	DataDir   string `json:"data_dir"`
	PublicURL string `json:"public_url"`
	HTTPAddr  string `json:"http_addr"`
	TLS       struct {
		Cert string `json:"cert"`
		Key  string `json:"key"`
	} `json:"tls"`
	TrustedProxies []string        `json:"trusted_proxies"`
	SSHAddr        string          `json:"ssh_addr"`
	MetricsAddr    string          `json:"metrics_addr"` // "": no metrics
	Database       string          `json:"database"`
	Contents       json.RawMessage `json:"contents"`
	InternalAddr   string          `json:"internal_addr"`
	OutgoingHosts  []string        `json:"outgoing_hosts"` // host:port that an import may reach on any address
	AnonymousRead  bool            `json:"anonymous_read"`
	Issuers        []access.Issuer `json:"issuers"`

	host    string // of public_url, as access.Host wants it
	proxies []netip.Prefix
	bucket  *store.BucketConfig // of contents; nil: disk
}

// Bucket opens the bucket of contents, nil if they are on disk.
func (c *Config) Bucket() (*store.Bucket, error) {
	if c.bucket == nil {
		return nil, nil
	}
	return store.OpenBucket(*c.bucket)
}

// Store is the native store of this configuration.
func (c *Config) Store(d *db.DB) (*store.Store, error) {
	b, err := c.Bucket()
	if err != nil {
		return nil, err
	}
	s := store.New(d, c.DataDir)
	if b != nil {
		s.UseBucket(b)
	}
	return s, nil
}

// Load reads a configuration file and refuses what this release cannot do.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	c := &Config{HTTPAddr: "127.0.0.1:8080", TrustedProxies: []string{"127.0.0.1/32"},
		MetricsAddr: "127.0.0.1:9464", Database: "sqlite", Contents: json.RawMessage(`"disk"`)}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(c); err != nil {
		return nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("configuration %s: there is more after the object", path)
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("configuration %s: %w", path, err)
	}
	return c, nil
}

func (c *Config) check() error {
	if c.DataDir == "" {
		return errors.New("data_dir is missing")
	}
	abs, err := filepath.Abs(c.DataDir)
	if err != nil {
		return err
	}
	c.DataDir = abs
	u, err := url.Parse(c.PublicURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return errors.New("public_url is an http or https URL")
	}
	c.host = strings.ToLower(u.Hostname())
	// db.Open checks the URL itself: the password and sslmode.
	if c.Database != "sqlite" && !strings.HasPrefix(c.Database, "postgres://") && !strings.HasPrefix(c.Database, "postgresql://") {
		return errors.New(`database is "sqlite" or a postgres:// URL`)
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		return errors.New("tls has both cert and key, or neither")
	}
	for _, s := range c.TrustedProxies {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, err := netip.ParseAddr(s)
			if err != nil {
				return fmt.Errorf("trusted_proxies: %q is no address and no prefix", s)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		c.proxies = append(c.proxies, p)
	}
	if c.bucket, err = store.ParseContents(c.Contents); err != nil {
		return err
	}
	if c.InternalAddr != "" {
		if err := c.checkInternal(); err != nil {
			return fmt.Errorf("internal_addr: %w", err)
		}
	}
	return access.CheckIssuers(c.Issuers, strings.TrimSuffix(c.PublicURL, "/"))
}

// checkInternal refuses a shape that cannot have several servers. The address is
// written into the row of this server, so others must reach it as it stands.
func (c *Config) checkInternal() error {
	if c.Database == "sqlite" || c.bucket == nil {
		return errors.New("several servers need PostgreSQL and object storage")
	}
	host, port, err := net.SplitHostPort(c.InternalAddr)
	if err != nil {
		return err
	}
	if !reachable(host) {
		return errors.New("name the host or address at which the other servers reach this one")
	}
	// Git traffic uses the next port.
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 || n == 65535 {
		return errors.New("the port is a number from 1 to 65534")
	}
	return nil
}

var (
	hostName = regexp.MustCompile(`^([A-Za-z0-9_-]+\.)*[A-Za-z0-9_-]+\.?$`)
	// A name that ends in a number is read as an IPv4 address: "0" is 0.0.0.0.
	endsInNumber = regexp.MustCompile(`(^|\.)([0-9]+|0[xX][0-9a-fA-F]*)\.?$`)
)

// reachable says whether host can name one machine for the others.
func reachable(host string) bool {
	a, err := netip.ParseAddr(host)
	if err != nil {
		return hostName.MatchString(host) && !endsInNumber.MatchString(host)
	}
	a = a.WithZone("").Unmap()
	return !a.IsUnspecified() && !a.IsMulticast() && a != netip.AddrFrom4([4]byte{255, 255, 255, 255})
}

// DSN is the database as db.Open takes it.
func (c *Config) DSN() string {
	if c.Database == "sqlite" {
		return filepath.Join(c.DataDir, "tal.db")
	}
	return c.Database
}

// Host is the host of public_url, in lower case and without the port.
func (c *Config) Host() string { return c.host }

func (c *Config) trusted(a netip.Addr) bool {
	for _, p := range c.proxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
