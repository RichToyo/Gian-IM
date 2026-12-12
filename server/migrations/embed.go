package migrations

import "embed"

// FS contains the embedded MySQL 8.0 SQL migrations.
//
//go:embed *.sql
var FS embed.FS
