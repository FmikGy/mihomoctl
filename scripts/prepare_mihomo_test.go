package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareMihomoPinsStableAssetsAndRejectsBadReleases(t *testing.T) {
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required for release packaging")
	}
	root := t.TempDir()
	scripts := filepath.Join(root, "scripts")
	if err := os.Mkdir(scripts, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"prepare-mihomo.sh", "validate-release-version.sh"} {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scripts, file), body, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const curl = `#!/usr/bin/env bash
set -eu
case "${!#}" in
	https://api.github.com/repos/MetaCubeX/mihomo/releases/latest)
		sum="$(printf core | gzip -n | sha256sum)"
		cat <<JSON
{"tag_name":"v1.2.3","prerelease":$PRERELEASE,"draft":false,"assets":[
  {"name":"mihomo-linux-amd64-v3-v1.2.3.gz","digest":"sha256:wrong"},
  {"name":"mihomo-linux-amd64-v1-v1.2.3.gz","digest":"sha256:${sum%% *}"},
  {"name":"mihomo-linux-arm64-v1.2.3.gz","digest":"sha256:${sum%% *}"}
]}
JSON
		;;
	https://raw.githubusercontent.com/MetaCubeX/mihomo/v1.2.3/LICENSE)
		echo "GNU GENERAL PUBLIC LICENSE" ;;
	https://github.com/MetaCubeX/mihomo/releases/download/v1.2.3/mihomo-linux-*-v1.2.3.gz)
		printf '%s' "$PAYLOAD" | gzip -n ;;
	*) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		prerelease, payload string
		ok                  bool
	}{
		{"true", "core", false},
		{"false", "corrupt", false},
		{"false", "core", true},
	} {
		cmd := exec.Command("bash", "scripts/prepare-mihomo.sh")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "GITHUB_TOKEN=", "PRERELEASE="+tc.prerelease, "PAYLOAD="+tc.payload)
		out, err := cmd.CombinedOutput()
		if (err == nil) != tc.ok {
			t.Fatalf("prepare %+v: %v\n%s", tc, err, out)
		}
	}
	for arch, variant := range map[string]string{"amd64": "amd64-v1", "arm64": "arm64"} {
		body, err := os.ReadFile(filepath.Join(root, "packaging/bundle", arch, "mihomo.json"))
		if err != nil || !strings.Contains(string(body), "/v1.2.3/mihomo-linux-"+variant+"-v1.2.3.gz") {
			t.Fatalf("bad %s manifest: %s, %v", arch, body, err)
		}
	}
}
