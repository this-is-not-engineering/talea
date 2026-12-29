package db

import (
	"context"
	"io/fs"
)

func (d *DB) MigrateFrom(ctx context.Context, dir fs.FS) error { return d.migrate(ctx, dir) }

func (d *DB) LostRace(err error) bool { return d.lostRace(err) }

func CheckSettings(version int, encoding, provider, collate, fsync, fpw string) error {
	return pgSettings{version: version, encoding: encoding, provider: provider, collate: collate, fsync: fsync, fullPageWrites: fpw}.check()
}
