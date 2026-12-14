package packs

import "embed"

// BuiltinFS embeds the default standalone starter workflow packs so Studio Hub
// can boot as a single self-contained binary even when STUDIO_PACKS_DIR is not mounted.
//
//go:embed */pack.json
var BuiltinFS embed.FS
