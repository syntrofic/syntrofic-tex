// Package texprofiles defines the server's trusted TeX Live image catalog.
package texprofiles

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

const (
	DefaultName           = "texlive-full:2026.1"
	DefaultImage          = "ghcr.io/ayaka-notes/texlive-full:2026.1@sha256:78f172648c2740bf9fe838863c2123bb043e4283cc3ec424e77733054dca47aa"
	DefaultTimeoutSeconds = 180
)

var (
	profileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]*:[a-z0-9][a-z0-9_.-]*$`)
	imageRef    = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9._:/-]*@)?sha256:[0-9a-f]{64}$`)
	imageUser   = regexp.MustCompile(`^(?:[1-9][0-9]*|[a-z_][a-z0-9_-]*)(?::(?:[1-9][0-9]*|[a-z_][a-z0-9_-]*))?$`)
	builtin     = Profile{Name: DefaultName, Image: DefaultImage, Description: "TeX Live 2026", User: "tex"}
)

type Profile struct {
	Name        string `json:"name"`
	Image       string `json:"image"`
	Description string `json:"description"`
	User        string `json:"user"`
}

type PNG struct {
	Image    string
	MinBytes int
}

// Execution identifies the exact toolchain selected for a submitted build.
type Execution struct {
	Image string
	User  string
	PNG   PNG `json:",omitzero"`
}

type Option struct {
	Name        string `json:"imageName"`
	Description string `json:"imageDesc"`
	Allowed     bool   `json:"allowed"`
}

type Catalog struct {
	profiles       []Profile
	selected       Profile
	png            PNG
	timeoutSeconds int
}

func (c Catalog) WithCompileTimeout(value string) (Catalog, error) {
	if value == "" {
		return c, nil
	}
	seconds, err := strconv.ParseInt(value, 10, 32)
	if err != nil || seconds < 1 {
		return Catalog{}, errors.New("SYNTROFIC_TEX_COMPILE_TIMEOUT_SECONDS must be a positive integer")
	}
	c.timeoutSeconds = int(seconds)
	return c, nil
}

func (c Catalog) CompileTimeoutSeconds() int {
	if c.timeoutSeconds != 0 {
		return c.timeoutSeconds
	}
	return DefaultTimeoutSeconds
}

// Parse loads optional operator-supplied profiles and an optional PNG converter.
// Images are immutable references already installed on the worker.
func Parse(raw, defaultName, pngImage, pngMinBytes string) (Catalog, error) {
	c := Catalog{profiles: []Profile{builtin}, selected: builtin}
	if raw != "" {
		var profiles []Profile
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&profiles); err != nil || profiles == nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
			return Catalog{}, errors.New("TeX Live profiles must be a JSON array of profile objects")
		}
		seen := make(map[string]bool)
		for _, profile := range profiles {
			if len(profile.Name) > 128 || !profileName.MatchString(profile.Name) || seen[profile.Name] {
				return Catalog{}, errors.New("TeX Live profile names must be unique image names with tags")
			}
			if !imageRef.MatchString(profile.Image) || len(profile.Image) > 512 {
				return Catalog{}, fmt.Errorf("TeX Live profile %q requires an immutable image digest", profile.Name)
			}
			if profile.User == "" {
				profile.User = "tex"
			}
			uid, gid, hasGroup := strings.Cut(profile.User, ":")
			if !imageUser.MatchString(profile.User) || uid == "root" || (hasGroup && gid == "root") {
				return Catalog{}, fmt.Errorf("TeX Live profile %q requires an unprivileged user", profile.Name)
			}
			if strings.TrimSpace(profile.Description) == "" {
				profile.Description = profile.Name
			}
			seen[profile.Name] = true
			if profile.Name == DefaultName {
				c.profiles[0] = profile
				c.selected = profile
			} else {
				c.profiles = append(c.profiles, profile)
			}
		}
	}
	if defaultName != "" {
		selected, ok := c.Resolve(defaultName)
		if !ok {
			return Catalog{}, errors.New("default TeX Live profile is absent from the catalog")
		}
		c.selected = selected
	}
	if pngImage != "" {
		if !imageRef.MatchString(pngImage) || len(pngImage) > 512 {
			return Catalog{}, errors.New("PNG converter image requires an immutable image digest")
		}
		c.png = PNG{Image: pngImage, MinBytes: 1 << 20}
		if pngMinBytes != "" {
			minBytes, err := strconv.Atoi(pngMinBytes)
			if err != nil || minBytes < 1 || minBytes > 64<<20 {
				return Catalog{}, errors.New("PNG minimum file size must be between 1 and 67108864 bytes")
			}
			c.png.MinBytes = minBytes
		}
	}
	return c, nil
}

func (c Catalog) Default() Profile {
	if c.selected.Name == "" {
		return builtin
	}
	return c.selected
}

func (c Catalog) Profiles() []Profile {
	if len(c.profiles) == 0 {
		return []Profile{builtin}
	}
	return append([]Profile(nil), c.profiles...)
}

func (c Catalog) Options() []Option {
	profiles := c.Profiles()
	options := make([]Option, 0, len(profiles))
	for _, profile := range profiles {
		options = append(options, Option{Name: profile.Name, Description: profile.Description, Allowed: true})
	}
	return options
}

func (c Catalog) PNG() PNG { return c.png }

func (c Catalog) Execution(name, compiler string, optimizePNG bool) (Execution, bool) {
	profile, ok := c.Resolve(name)
	if !ok {
		return Execution{}, false
	}
	execution := Execution{Image: profile.Image, User: profile.User}
	// The pdfTeX image reader detects PDF by content even under a .png name.
	if compiler == "pdflatex" && optimizePNG {
		execution.PNG = c.PNG()
	}
	return execution, true
}

// ImageName converts the full upstream tag stored on imported projects to the
// bare project setting displayed by the editor.
func ImageName(name string) string {
	if name == "" {
		return ""
	}
	bare, _, _ := strings.Cut(path.Base(name), "@")
	return strings.ToLower(bare)
}

func (c Catalog) Resolve(name string) (Profile, bool) {
	if name == "" {
		return c.Default(), true
	}
	for _, profile := range c.Profiles() {
		if ImageName(name) == profile.Name || name == profile.Image {
			return profile, true
		}
	}
	return Profile{}, false
}
