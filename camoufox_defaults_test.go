package goandbypasscloudflare

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCamoufoxDefaultsMergeWithEnvironment(t *testing.T) {
	t.Setenv("CAMOU_CONFIG", "")
	t.Setenv("CAMOU_CONFIG_1", `{"navigator.hardwareConcurrency":7}`)
	t.Setenv("CAMOU_PREFS", "")
	t.Setenv("CAMOU_PREFS_1", `{"custom.camoufox.pref":true}`)

	ensureCamouMainWorld()

	var cfg map[string]any
	if err := json.Unmarshal([]byte(os.Getenv("CAMOU_CONFIG_1")), &cfg); err != nil {
		t.Fatalf("invalid merged config: %v", err)
	}
	if cfg["navigator.hardwareConcurrency"] != float64(7) {
		t.Fatalf("environment override was not preserved: %v", cfg["navigator.hardwareConcurrency"])
	}
	if cfg["webGl:vendor"] == nil || cfg["webGl:renderer"] == nil || cfg["webGl:parameters"] == nil {
		t.Fatal("default WebGL fingerprint fields are missing")
	}
	if cfg["allowMainWorld"] != true || cfg["forceScopeAccess"] != true {
		t.Fatalf("required Camoufox flags missing: %v", cfg)
	}

	dir := t.TempDir()
	if err := writeCamoufoxStartupPrefs(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "user.js"))
	if err != nil {
		t.Fatal(err)
	}
	prefs := string(raw)
	for _, want := range []string{
		`user_pref("custom.camoufox.pref", true);`,
		`user_pref("webgl.force-enabled", true);`,
		`user_pref("webgl.enable-webgl2", true);`,
		`user_pref("media.peerconnection.enabled", false);`,
	} {
		if !strings.Contains(prefs, want) {
			t.Fatalf("user.js missing %q:\n%s", want, prefs)
		}
	}
	var envPrefs map[string]any
	if err := json.Unmarshal([]byte(os.Getenv("CAMOU_PREFS_1")), &envPrefs); err != nil {
		t.Fatalf("invalid CAMOU_PREFS_1: %v", err)
	}
	if envPrefs["custom.camoufox.pref"] != true || envPrefs["webgl.force-enabled"] != true {
		t.Fatalf("startup prefs environment missing merged values: %v", envPrefs)
	}
}

func TestEnsureCamoufoxFontConfigUsesBundledFonts(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"L", "LM", "LMW", "LW", "M", "MW", "W"} {
		if err := os.MkdirAll(filepath.Join(dir, "fonts", name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "fontconfig", "linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	template := "<fontconfig>\n\t<dir prefix=\"cwd\">fonts</dir>\n</fontconfig>\n"
	if err := os.WriteFile(filepath.Join(dir, "fontconfig", "linux", "fonts.conf"), []byte(template), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FONTCONFIG_FILE", "")
	ensureCamoufoxFontConfig(filepath.Join(dir, "camoufox-bin"))
	path := os.Getenv("FONTCONFIG_FILE")
	if path == "" {
		t.Fatal("FONTCONFIG_FILE was not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)
	for _, name := range []string{"L", "LM", "LMW", "LW"} {
		want := "<dir>" + filepath.Join(dir, "fonts", name) + "</dir>"
		if !strings.Contains(content, want) {
			t.Fatalf("generated fontconfig missing %q:\n%s", want, content)
		}
	}
	for _, name := range []string{"M", "MW", "W"} {
		unwanted := "<dir>" + filepath.Join(dir, "fonts", name) + "</dir>"
		if strings.Contains(content, unwanted) {
			t.Fatalf("generated fontconfig includes non-Linux font directory %q:\n%s", unwanted, content)
		}
	}
	if strings.Contains(content, `prefix="cwd"`) {
		t.Fatalf("relative font directory was not replaced:\n%s", content)
	}
}
