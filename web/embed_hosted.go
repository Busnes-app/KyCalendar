//go:build kyhosted

package web

import "embed"

// The private hosted build embeds the Krotri web app (`KY_BRAND=krotri`, web/dist-krotri).
//
//go:embed dist-krotri/*
var distFS embed.FS

const distDir = "dist-krotri"
