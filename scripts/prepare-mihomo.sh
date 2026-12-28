#!/usr/bin/env bash
set -euo pipefail

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
work="$(mktemp -d)"
trap 'rm -rf -- "$work"' EXIT
fetch=(curl --fail --silent --show-error --location --proto '=https' --connect-timeout 10 --max-time 180 --retry 3)
auth=()
if [[ -n "${GITHUB_TOKEN:-}" ]]; then
	auth=(-H "Authorization: Bearer $GITHUB_TOKEN")
fi

# Resolve the stable tag once, so both packages use the same release.
"${fetch[@]}" "${auth[@]}" https://api.github.com/repos/MetaCubeX/mihomo/releases/latest > "$work/release.json"
tag="$(jq -er 'select(.draft == false and .prerelease == false) | .tag_name' "$work/release.json")"
bash scripts/validate-release-version.sh "$tag"
echo "Bundling MetaCubeX/mihomo $tag"

out=packaging/bundle
mkdir -p "$out"
"${fetch[@]}" "https://raw.githubusercontent.com/MetaCubeX/mihomo/$tag/LICENSE" > "$out/LICENSE.mihomo"
grep -q 'GNU GENERAL PUBLIC LICENSE' "$out/LICENSE.mihomo"
source_url="https://github.com/MetaCubeX/mihomo/tree/$tag"
printf 'Bundled [Mihomo %s](%s) (GPLv3). [Corresponding source](https://github.com/MetaCubeX/mihomo/archive/refs/tags/%s.tar.gz)\n' \
	"$tag" "$source_url" "$tag" > "$out/release.md"

for arch in amd64 arm64; do
	# The unqualified amd64 build can require newer CPU instructions.
	if [[ "$arch" == amd64 ]]; then
		variants=(amd64-v1 amd64-compatible)
	else
		variants=(arm64)
	fi
	for variant in "${variants[@]}"; do
		name="mihomo-linux-$variant-$tag.gz"
		digest="$(jq -r --arg name "$name" '.assets[] | select(.name == $name) | .digest' "$work/release.json")"
		[[ -z "$digest" ]] || break
	done
	if [[ ! "$digest" =~ ^sha256:[[:xdigit:]]{64}$ ]]; then
		echo "Missing stable $arch asset or SHA-256 for Mihomo $tag" >&2
		exit 1
	fi
	url="https://github.com/MetaCubeX/mihomo/releases/download/$tag/$name"
	"${fetch[@]}" "$url" > "$work/$name"
	printf '%s  %s\n' "${digest#sha256:}" "$work/$name" | sha256sum --check
	gzip -t "$work/$name"
	mkdir -p "$out/$arch"
	mv "$work/$name" "$out/$arch/mihomo.gz"
	jq -n --arg version "$tag" --arg arch "$arch" --arg sha256 "${digest#sha256:}" \
		--arg url "$url" --arg source "$source_url" \
		'{version: $version, arch: $arch, sha256: $sha256, url: $url, source: $source}' > "$out/$arch/mihomo.json"
done
