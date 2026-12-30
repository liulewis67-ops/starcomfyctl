package starcomfyctl

import "embed"

// BundledFS embeds the 12 built-in ComfyUI API workflow JSON files and models.json.
//
//go:embed workflows/*.json models.json
var BundledFS embed.FS
