package main

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed res
var embeddedAssets embed.FS

// Assets serves the bundled resources independently of the working directory.
// It is also used by legacy builds passing -tags vfs.
var Assets http.FileSystem = bundledAssets()

func bundledAssets() http.FileSystem {
	assets, err := fs.Sub(embeddedAssets, "res")
	if err != nil {
		panic(err)
	}
	return http.FS(assets)
}
