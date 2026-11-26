package main

import (
	"io"
	"os"
	"testing"
)

func TestEmbeddedAssetsOutsideWorkingDirectory(t *testing.T) {
	// The bundled UI must work when launched by a service with an unrelated cwd.
	t.Chdir(string(os.PathSeparator))
	f, err := Assets.Open("/index.html")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	body, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) == 0 {
		t.Fatal("empty embedded index.html")
	}
	js, err := Assets.Open("/js/index.js")
	if err != nil {
		t.Fatal(err)
	}
	js.Close()
}
