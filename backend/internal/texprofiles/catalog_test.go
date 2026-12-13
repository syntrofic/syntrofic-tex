package texprofiles

import (
	"strings"
	"testing"
)

func TestCatalogUsesConfiguredImagesAndPNGIdentity(t *testing.T) {
	image := "ghcr.io/example/texlive-full:2025.1@sha256:" + strings.Repeat("a", 64)
	png := "sha256:" + strings.Repeat("b", 64)
	catalog, err := Parse(`[{"name":"texlive-full:2025.1","image":"`+image+`","description":"TeX Live 2025"}]`, "texlive-full:2025.1", png, "4096")
	if err != nil {
		t.Fatal(err)
	}
	if got := catalog.Default(); got.Name != "texlive-full:2025.1" || got.Image != image || got.User != "tex" {
		t.Fatalf("unexpected default: %+v", got)
	}
	if got, ok := catalog.Execution("quay.io/sharelatex/texlive-full:2025.1", "pdflatex", true); !ok || got.Image != image || got.PNG != (PNG{Image: png, MinBytes: 4096}) {
		t.Fatalf("unexpected selected toolchain: %+v, %v", got, ok)
	}
	if got, ok := catalog.Execution(DefaultName, "xelatex", true); !ok || got.Image != DefaultImage || got.PNG.Image != "" {
		t.Fatalf("unexpected XeLaTeX toolchain: %+v, %v", got, ok)
	}
	if _, ok := catalog.Resolve("ghcr.io/example/texlive-full:2010"); ok {
		t.Fatal("accepted an unavailable legacy image")
	}
	if len(catalog.Options()) != 2 {
		t.Fatal("configured and pinned options must both be available")
	}
	for _, raw := range []string{
		`[{"name":"texlive-full:2025.1","image":"docker.io/library/alpine:latest"}]`,
		`[{"name":"texlive-full:2025.1","image":"` + image + `","user":"root"}]`,
		`[{"name":"texlive-full:2025.1","image":"` + image + `","user":"tex:0"}]`,
		`[{"name":"texlive-full:2025.1","image":"` + image + `","user":"tex:root"}]`,
		`[{"name":"texlive-full:2025.1","image":"` + image + `","user":"1000:0"}]`,
		`[{"name":"texlive-full:2025.1","image":"` + image + `","user":"00:0"}]`,
		`[{"name":"texlive-full:2025.1","image":"` + image + `"},{"name":"texlive-full:2025.1","image":"` + image + `"}]`,
	} {
		if _, err := Parse(raw, "", "", ""); err == nil {
			t.Fatalf("accepted invalid profiles: %s", raw)
		}
	}
}
