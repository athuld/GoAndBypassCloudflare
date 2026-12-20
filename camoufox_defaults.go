package goandbypasscloudflare

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

//go:embed camoufox_default_config.json
var camoufoxDefaultConfigJSON []byte

//go:embed camoufox_default_prefs.json
var camoufoxDefaultPrefsJSON []byte

func defaultCamoufoxConfig() map[string]any {
	cfg := map[string]any{}
	if json.Unmarshal(camoufoxDefaultConfigJSON, &cfg) != nil {
		return map[string]any{}
	}
	return cfg
}

func defaultCamoufoxPrefs() map[string]any {
	prefs := map[string]any{}
	if json.Unmarshal(camoufoxDefaultPrefsJSON, &prefs) != nil {
		return map[string]any{}
	}
	return prefs
}

// ensureCamoufoxFontConfig points Gecko at Camoufox's bundled fonts using an
// absolute fontconfig file. The shipped template uses a cwd-relative path,
// which does not resolve when the browser is launched from another directory.
func ensureCamoufoxFontConfig(bin string) {
	camouEnvMu.Lock()
	defer camouEnvMu.Unlock()
	if strings.TrimSpace(os.Getenv("FONTCONFIG_FILE")) != "" {
		return
	}
	installDir := filepath.Dir(bin)
	templates := []string{
		filepath.Join(installDir, "fontconfig", "linux", "fonts.conf"),
		filepath.Join(installDir, "fontconfig", "fonts.conf"),
		filepath.Join(installDir, "fonts.conf"),
	}
	var template string
	for _, path := range templates {
		if raw, err := os.ReadFile(path); err == nil {
			template = string(raw)
			break
		}
	}
	if template == "" {
		return
	}
	const relativeDir = `<dir prefix="cwd">fonts</dir>`
	if strings.Contains(template, relativeDir) {
		var dirs []string
		for _, name := range []string{"L", "LM", "LMW", "LW", "M", "MW", "W"} {
			path := filepath.Join(installDir, "fonts", name)
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				dirs = append(dirs, "\t<dir>"+xmlEscape(path)+"</dir>")
			}
		}
		if len(dirs) == 0 {
			return
		}
		template = strings.Replace(template, relativeDir, strings.Join(dirs, "\n"), 1)
	}
	sum := sha256.Sum256([]byte(template))
	path := filepath.Join(os.TempDir(), "cfb-fontconfig-"+hex.EncodeToString(sum[:8])+".conf")
	if _, err := os.Stat(path); err != nil {
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, []byte(template), 0o644); err != nil {
			return
		}
		if err := os.Rename(tmp, path); err != nil {
			_ = os.Remove(tmp)
			return
		}
	}
	_ = os.Setenv("FONTCONFIG_FILE", path)
}

func xmlEscape(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return replacer.Replace(value)
}
