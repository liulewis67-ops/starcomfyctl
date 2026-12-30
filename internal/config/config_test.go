package config_test

import (
	"path/filepath"
	"testing"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/config"
)

func TestConfigSecurityValidations(t *testing.T) {
	root := t.TempDir()
	ws := filepath.ToSlash(filepath.Join(root, "workspace"))
	hub := filepath.ToSlash(filepath.Join(root, "hub"))
	loc := config.Locations{
		ConfigPath: filepath.Join(root, "home", "config.toml"),
		DBPath:     filepath.Join(root, "home", "jobs.db"),
	}

	baseHeader := `schema_version = 1
[defaults]
profile = "p"
[paths]
workspace = "` + ws + `"
inputs = ["assets"]
outputs = "outputs"
workflows = "workflows"
`

	badConfigs := []struct {
		name string
		body string
	}{
		{
			name: "non_loopback_http",
			body: baseHeader + `[profiles.p]
backend = "http"
gpu = "auto"
url = "http://comfy.example.com:8188"
`,
		},
		{
			name: "url_with_userinfo",
			body: baseHeader + `[profiles.p]
backend = "http"
gpu = "auto"
url = "https://user:pass@comfy.example.com"
`,
		},
		{
			name: "url_with_query",
			body: baseHeader + `[profiles.p]
backend = "http"
gpu = "auto"
url = "https://comfy.example.com?token=secret"
`,
		},
		{
			name: "url_with_subpath",
			body: baseHeader + `[profiles.p]
backend = "http"
gpu = "auto"
url = "https://comfy.example.com/prompt"
`,
		},
		{
			name: "inline_secret_field",
			body: baseHeader + `[profiles.p]
backend = "http"
gpu = "auto"
url = "https://comfy.example.com"
auth = "cloudflare"
client_id_env = "CF_ID"
client_secret = "raw-secret-not-allowed"
`,
		},
		{
			name: "drive_auto_gpu_rejected",
			body: baseHeader + `[profiles.p]
backend = "drive"
gpu = "auto"
hub = "` + hub + `"
`,
		},
	}

	for _, tc := range badConfigs {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.ParseAndValidate([]byte(tc.body), loc)
			ae := apperr.As(err)
			if ae == nil || ae.Code != apperr.CodeConfigInvalid || ae.ExitCode != 3 {
				t.Fatalf("case %s expected CONFIG_INVALID (exit 3), got %v", tc.name, err)
			}
		})
	}

	// SQLite jobs.db placed inside Drive Hub directory must be rejected!
	dbInsideHub := config.Locations{
		ConfigPath: filepath.Join(root, "home", "config.toml"),
		DBPath:     filepath.Join(root, "hub", "state", "jobs.db"),
	}
	driveCfg := baseHeader + `[profiles.p]
backend = "drive"
gpu = "l4"
hub = "` + hub + `"
`
	if _, err := config.ParseAndValidate([]byte(driveCfg), dbInsideHub); apperr.As(err) == nil || apperr.As(err).Code != apperr.CodeConfigInvalid {
		t.Fatalf("expected jobs.db inside Drive Hub to be rejected with CONFIG_INVALID, got %v", err)
	}
}

func TestResolveLocationsDefaultHomeDir(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("STARCOMFYCTL_HOME", "")
	t.Setenv("USERPROFILE", fakeHome)
	t.Setenv("HOME", fakeHome)

	loc, err := config.ResolveLocations("")
	if err != nil {
		t.Fatalf("ResolveLocations failed: %v", err)
	}
	wantCfg := filepath.Join(fakeHome, ".starcomfyctl", "config.toml")
	wantDB := filepath.Join(fakeHome, ".starcomfyctl", "jobs.db")
	if loc.ConfigPath != wantCfg || loc.DBPath != wantDB {
		t.Fatalf("expected (%s, %s), got (%s, %s)", wantCfg, wantDB, loc.ConfigPath, loc.DBPath)
	}
}
