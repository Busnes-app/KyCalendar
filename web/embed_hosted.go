//go:build kyhosted

package web

import "embed"

// The private hosted build embeds the Krotri web app (`KY_BRAND=krotri`, web/hosted/dist).
//
//go:embed hosted/dist/* hosted/dist/assets/calendar-*.wasm
var distFS embed.FS

const distDir = "hosted/dist"

const hostedAssets = true

const scriptSources = "'self' 'wasm-unsafe-eval'"
