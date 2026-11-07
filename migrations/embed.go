// Package migrations embeds the versioned SQL migrations so a single binary can
// bootstrap any supported database without shipping .sql files alongside it.
package migrations

import "embed"

// FS contains migrations/<dialect>/<version>.sql for every supported engine.
//
//go:embed postgres/*.sql mysql/*.sql sqlite/*.sql
var FS embed.FS
