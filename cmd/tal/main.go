// Command tal is the Talea server and its command line.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/server"
	"github.com/this-is-not-engineering/talea/internal/store"
)

const usage = `usage: tal <command>

On the machine of the server, each with [--config file]:
  serve
  admin init --name <account>
  admin key-new
  admin key-revoke <public key or SHA256 fingerprint>
  backup <dir>
  restore <dir>
  verify [--rebuild]
  db restored
  db copy --to <database>      sqlite or a postgres:// URL, as in "database"
  contents copy --to <file>    the file holds the wanted value of "contents"

Sign in at the identity provider of a server (or set TAL_TOKEN):
  login [<url>] [--device] [--issuer <url>]
  logout [<url>]
  credential <get|store|erase>    for git, set up by login

With TAL_SERVER, and TAL_TOKEN or a sign-in:
  upload <repo> <file>
  cat <repo> <path> [--rev <rev>]
  ls <repo> [<path>] [--rev <rev>] [--glob <glob>] [--json]
  show <repo> [<rev>] [--json]
  changeset create <repo> --parent <id|none> (-m <text> | -F <file>)
      [--put <path>[=<file>]]... [--delete <path>]... [--input <file.json|->] [--json]
  log <repo> [<rev>] [--path <p>] [--base <rev>] [--first-parent] [-n <n>] [--json]
  diff <repo> <rev> [--base <rev>] [--merge-base] [--glob <glob>] [--stat] [--json]
  land <repo> <changeset> [--to <branch>] [--how rebase|merge|squash|exact] [-m <text>]
      [--dry-run] [--json] [--source-repo <fork>]
  import <url|directory|bundle> <repo> [--json]
  import --follow <url> <repo> [--json]
  import --stop <repo>
  follow start <repo> in|out <url> [--json]
  follow get <repo> [--json]
  follow run <repo> [--overwrite <ref>=<found>]... [--json]
  follow switch <repo> in|out [--json]
  follow stop <repo> [--json]
  removal create [<repo>] [--literals-file <file|->] [--file <path>[@<rev>]]... [--changeset <id>]...
      [--tag <name>]... [--whole-repo] [--all-pools] [--from <removal id>] --reason <text>
  removal get <removal id>
  removal list [<repo>] [--cursor <cursor>]
  removal start <removal id> <plan id>
  removal cancel <removal id>
  git-id-lookup <repo> <id...|->    prints "old new" for each replaced git id
  ssh-key add <file.pub> [--label <text>] [--days <n>] [--json]
  ssh-key list [<account>] [--json]
  ssh-key revoke <key id>
  check list <repo> <rev> [--ref <branch>] [--wait] [--json]
  check set <repo> <changeset> <name> <requested|pass|fail> [--output <file|->] [--source-repo <fork>]
  runner <name> <minutes> <command> [argument...]
  repo create <owner/name> [--public] [--default-branch <branch>]
  repo fork <repo> <owner/name>
  repo rename <repo> <owner/name>
  repo set <repo> [--public|--private] [--confirm-forks <id,id>] [--default-branch <branch>] [--archive|--unarchive] [--unfork]
  repo delete <repo>
  repo restore <repo>
  repo place <repo> [--home <server>] [--read-copies <n>] [--json]
  server list [--json]
  member set <group> <account> [--remove]
  trust add <service> --issuer <url> --claim <name=value>... --in <place> --right <right>...
      [--ref <pattern>]... [--path <path>]... [--check <pattern>]...
  trust remove <service> --issuer <url> --claim <name=value>...
  trust list <service> [--json]
  identity set <account> --issuer <url> --subject <sub> [--remove]
  principal create <person|agent|service|group> <name> [--display <text>]
  grant set <account> --in <place> --right <right> [--ref <pattern>|--check <pattern>]
      [--expires <time>] [--remove]
  agent token (<agent>|--as <service>) --in <place> --right <right>... [--ref <pattern>]...
      [--path <path>]... [--check <pattern>]... [--hours <n>] [--label <text>]
  mcp    with TAL_TOKEN only
`

func main() {
	// Started by git through a link in data_dir/hooks (servers.md).
	if gitcopy.IsHook(os.Args[0]) {
		os.Exit(gitcopy.RunHook(os.Args[0], os.Stdin, os.Stdout, os.Stderr))
	}
	ctx := context.Background()
	// tal mcp waits in a read of stdin, which no context ends: there a signal has
	// its usual effect.
	if len(os.Args) < 2 || os.Args[1] != "mcp" {
		var stop context.CancelFunc
		ctx, stop = signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
		defer stop()
		// A second signal ends the process at once.
		context.AfterFunc(ctx, stop)
	}
	err := run(ctx, os.Args[1:])
	switch {
	case err == nil:
	case errors.Is(err, errUsage):
		fmt.Fprintf(os.Stderr, "%v\n\n%s", err, usage)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "tal:", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("tal: wrong arguments")

// command is the parsed rest of a command line.
type command struct {
	*flag.FlagSet
	args []string
}

func newCommand(name string) *command {
	f := flag.NewFlagSet("tal "+name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	return &command{FlagSet: f}
}

// parse takes flags before, between and after the arguments, and wants between
// least and most arguments.
func (c *command) parse(args []string, least, most int) error {
	for {
		if err := c.Parse(args); err != nil {
			return fmt.Errorf("%w: %s: %v", errUsage, c.Name(), err)
		}
		if c.NArg() == 0 {
			break
		}
		c.args = append(c.args, c.Arg(0))
		args = c.Args()[1:]
	}
	if len(c.args) < least || len(c.args) > most {
		return fmt.Errorf("%w: %s", errUsage, c.Name())
	}
	return nil
}

// arg is the n-th argument, or "".
func (c *command) arg(n int) string {
	if n < len(c.args) {
		return c.args[n]
	}
	return ""
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	name, rest := args[0], args[1:]
	if (name == "admin" || name == "db" || name == "contents" || name == "changeset" || name == "ssh-key" || name == "check" || name == "repo" || name == "follow" || name == "member" || name == "principal" || name == "grant" || name == "agent" || name == "trust" || name == "removal" || name == "identity" || name == "server") && len(rest) > 0 {
		name, rest = name+" "+rest[0], rest[1:]
	}
	switch name {
	case "serve", "admin init", "admin key-new", "admin key-revoke", "backup", "restore", "verify", "db restored", "db copy", "contents copy":
		return local(ctx, name, rest)
	case "upload":
		return upload(ctx, rest)
	case "cat":
		return cat(ctx, rest)
	case "ls":
		return ls(ctx, rest)
	case "show":
		return show(ctx, rest)
	case "changeset create":
		return changesetCreate(ctx, rest)
	case "log":
		return logCommand(ctx, rest)
	case "diff":
		return diffCommand(ctx, rest)
	case "land":
		return landCommand(ctx, rest)
	case "import":
		return importCommand(ctx, rest)
	case "removal create":
		return removalCreate(ctx, rest)
	case "removal list":
		return removalList(ctx, rest)
	case "removal get", "removal start", "removal cancel":
		return removalOne(ctx, name, rest)
	case "git-id-lookup":
		return gitIDLookup(ctx, rest)
	case "follow start", "follow get", "follow run", "follow switch", "follow stop":
		return followCommand(ctx, name, rest)
	case "ssh-key add":
		return sshKeyAdd(ctx, rest)
	case "ssh-key list":
		return sshKeyList(ctx, rest)
	case "ssh-key revoke":
		return sshKeyRevoke(ctx, rest)
	case "check list":
		return checkList(ctx, rest)
	case "check set":
		return checkSet(ctx, rest)
	case "runner":
		return runner(ctx, rest)
	case "repo create":
		return repoCreate(ctx, rest)
	case "principal create":
		return principalCreate(ctx, rest)
	case "grant set":
		return grantSet(ctx, rest)
	case "agent token":
		return agentToken(ctx, rest)
	case "login":
		return login(ctx, rest)
	case "logout":
		return logout(ctx, rest)
	case "credential":
		return gitCredential(ctx, rest)
	case "trust add", "trust remove":
		return trustSet(ctx, name, rest)
	case "trust list":
		return trustList(ctx, rest)
	case "identity set":
		return identitySet(ctx, rest)
	case "repo fork":
		return repoFork(ctx, rest)
	case "repo rename":
		return repoRename(ctx, rest)
	case "repo set":
		return repoSet(ctx, rest)
	case "repo delete":
		return repoDelete(ctx, rest)
	case "repo restore":
		return repoRestore(ctx, rest)
	case "repo place":
		return repoPlace(ctx, rest)
	case "server list":
		return serverList(ctx, rest)
	case "member set":
		return memberSet(ctx, rest)
	case "mcp":
		return mcpProxy(ctx, rest, os.Stdin, os.Stdout)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("%w: no command %q", errUsage, name)
}

// local runs the commands that read the configuration and work on the files and
// the database.
func local(ctx context.Context, name string, args []string) error {
	c := newCommand(name)
	config := c.String("config", server.DefaultConfig, "")
	var account *string
	var rebuild *bool
	var to *string
	want := 0
	switch name {
	case "admin init":
		account = c.String("name", "", "")
	case "verify":
		rebuild = c.Bool("rebuild", false, "")
	case "db copy", "contents copy":
		to = c.String("to", "", "")
	case "backup", "restore", "admin key-revoke":
		want = 1
	}
	if err := c.parse(args, want, want); err != nil {
		return err
	}
	if account != nil && *account == "" {
		return fmt.Errorf("%w: admin init needs --name", errUsage)
	}
	if to != nil && *to == "" {
		return fmt.Errorf("%w: %s needs --to", errUsage, name)
	}
	cfg, err := server.Load(*config)
	if err != nil {
		return err
	}
	switch name {
	case "serve":
		log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
		slog.SetDefault(log)
		if err := undumpable(); err != nil {
			return err
		}
		return server.Run(ctx, cfg, log, nil)
	case "admin init":
		token, noSigningKey, err := server.Init(ctx, cfg, *account)
		if err != nil {
			return err
		}
		if noSigningKey {
			fmt.Fprintln(os.Stderr, "The database knows a signing key, and keys/signing_key is missing. None was made: "+
				"copy the file back, or run tal admin key-new.")
		}
		fmt.Fprintln(os.Stderr, "The token of "+*account+", valid for 90 days and shown this once:")
		fmt.Println(token)
		return nil
	case "admin key-new":
		if err := server.KeyNew(cfg); err != nil {
			return err
		}
		fmt.Println("A new keys/signing_key is written. Restart the server.")
		return nil
	case "admin key-revoke":
		return server.KeyRevoke(ctx, cfg, c.arg(0))
	}
	if name == "restore" { // a new machine may not have the directory yet
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			return err
		}
	}
	if err := server.CheckOwner(cfg.DataDir); err != nil {
		return err
	}
	switch name {
	case "restore":
		// The server is stopped: it holds this lock while it runs.
		lock, err := server.Lock(cfg.DataDir, 0)
		if err != nil {
			return err
		}
		defer lock.Close()
		bucket, err := cfg.Bucket()
		if err != nil {
			return err
		}
		sum, err := store.Restore(ctx, cfg.DSN(), cfg.DataDir, bucket, c.arg(0), printFault)
		if err == nil && sum.LeftOut > 0 {
			fmt.Fprintf(os.Stderr, "%d lost files of %d pools are not counted as faults, because a removal has not ended there; run \"tal verify\" when it has ended: a file it reports then was lost. A removal that runs again erases those for which no bytes are left.\n", sum.LeftOut, sum.LeftOutPools)
		}
		return verified(sum, err)
	case "db copy", "db restored":
		lock, err := server.Lock(cfg.DataDir, 0)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	// SQLite would make an empty database of a missing file.
	if cfg.Database == "sqlite" {
		if _, err := os.Stat(cfg.DSN()); err != nil {
			return fmt.Errorf("no database: %w", err)
		}
	}
	d, err := db.Open(ctx, cfg.DSN())
	if err != nil {
		return err
	}
	defer d.Close()
	s, err := cfg.Store(d)
	if err != nil {
		return err
	}
	switch name {
	case "contents copy":
		return copyContents(ctx, cfg, s, *to)
	case "db copy":
		return copyDatabase(ctx, cfg, d, *to)
	case "backup":
		path, err := s.Backup(ctx, cfg.DSN(), c.arg(0))
		if err != nil {
			return err
		}
		fmt.Println(path)
		fmt.Fprintln(os.Stderr, "keys/ is not in the backup: keep a copy of it in another place.")
		if s.Bucket() != nil {
			fmt.Fprintln(os.Stderr, "The contents are not in the backup either: keep versions of the bucket for 14 days.")
		}
		return nil
	case "verify":
		sum, err := s.Verify(ctx, *rebuild, printFault)
		if err == nil {
			var old int
			old, err = gitcopy.NoRetired(ctx, s, cfg.DataDir, printFault)
			sum.Faults += old
		}
		if err == nil {
			// --rebuild also asks for the complete check of the copies.
			err = gitcopy.CheckCopies(ctx, s, cfg.DataDir, *rebuild, &sum, printFault)
		}
		return verified(sum, err)
	default: // db restored
		return s.DBRestored(ctx)
	}
}

// copyDatabase is tal db copy: to is the wanted value of the setting database.
func copyDatabase(ctx context.Context, cfg *server.Config, d *db.DB, to string) error {
	wanted := *cfg
	wanted.Database = to
	if to != "sqlite" && !strings.HasPrefix(to, "postgres://") && !strings.HasPrefix(to, "postgresql://") {
		return fmt.Errorf(`%w: --to is sqlite or a postgres:// URL`, errUsage)
	}
	name, err := server.ServerName(cfg.DataDir)
	if err != nil {
		return err
	}
	if err := store.CopyDatabase(ctx, d, wanted.DSN(), name); err != nil {
		return err
	}
	old := "drop the old PostgreSQL database"
	if !d.Postgres() {
		old = "delete tal.db, tal.db-wal and tal.db-shm in " + cfg.DataDir
	}
	fmt.Fprintf(os.Stderr, "The database is copied. Set \"database\" and start the server.\n"+
		"When tal verify passes, %s: no removal reaches what is left there.\n", old)
	return nil
}

// copyContents is tal contents copy: the file at to holds the value of the
// setting contents that is wanted.
func copyContents(ctx context.Context, cfg *server.Config, s *store.Store, to string) error {
	raw, err := os.ReadFile(to)
	if err != nil {
		return err
	}
	bc, err := store.ParseContents(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", to, err)
	}
	var target *store.Bucket
	if bc != nil {
		if target, err = store.OpenBucket(*bc); err != nil {
			return err
		}
	}
	n, err := s.CopyContents(ctx, target, filepath.Join(cfg.DataDir, "git", "base"))
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "%d files copied. Stop the server, run this again, set \"contents\" and start it; then run tal verify.\n", n)
	return nil
}

func printFault(f store.Fault) { json.NewEncoder(os.Stdout).Encode(f) }

// verified prints the counts after the faults. A fault gives the exit code 1.
func verified(sum store.Summary, err error) error {
	if err != nil {
		return err
	}
	if err := json.NewEncoder(os.Stdout).Encode(sum); err != nil {
		return err
	}
	if sum.Faults > 0 {
		return fmt.Errorf("%d faults", sum.Faults)
	}
	return nil
}
