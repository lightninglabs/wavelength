#!/usr/bin/env bash
#
# gen_bindings.sh builds the gomobile bindings for sdk/wavewalletdk/mobile.
#
# It produces an Android .aar and/or an iOS .xcframework from the gomobile-safe
# facade. The embedded daemon (btcwallet / neutrino / lnd deps) is cross
# compiled via cgo using the Android NDK, so ANDROID_HOME and a modern JDK must
# be available.
#
# Usage:
#   ./gen_bindings.sh android   # build the Android .aar (default)
#   ./gen_bindings.sh ios       # build the iOS .xcframework (macOS + Xcode)
#   ./gen_bindings.sh all       # build both

set -euo pipefail

# The gomobile-safe package and the build tags it requires. The mobile tag is
# what gates the facade; wavewalletrpc + swapruntime pull in the embedded wallet
# RPC runtime (both are required by wavewalletdk.requireEmbeddedWalletRuntime).
MOBILE_PKG="github.com/lightninglabs/wavelength/sdk/wavewalletdk/mobile"
MOBILE_TAGS="mobile wavewalletrpc swapruntime"

# Android needs SQLite through the NDK's libc instead of modernc's raw Linux
# syscalls. Keep the iOS build on its existing driver.
ANDROID_TAGS="${MOBILE_TAGS} sqlite_cgo"

# Minimum Android API level. 21 (Lollipop) matches lnd-mobile.
ANDROID_API=21

# Newer Android devices use 16KB memory pages; link with a matching max page
# size so the .so loads on them. Mirrors lnd-mobile's ANDROID_EXTLDFLAGS.
ANDROID_MAX_PAGE_SIZE=16384

# Single-architecture iOS targets built sequentially to avoid launching three
# concurrent `go build` trees on memory-constrained macOS runners (which causes
# heavy swap thrashing once the embedded daemon graph outgrows 7 GB RAM).
IOS_DEVICE_TARGET="ios/arm64"
IOS_SIM_TARGETS=(
	"iossimulator/arm64"
	"iossimulator/amd64"
)

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BUILD_DIR="${BUILD_DIR:-${SCRIPT_DIR}/build}"

TMP_DIRS=()
cleanup_tmp_dirs() {
	local dir
	for dir in "${TMP_DIRS[@]+"${TMP_DIRS[@]}"}"; do
		rm -rf "${dir}"
	done
}
trap cleanup_tmp_dirs EXIT

# Resolve the Android SDK. The android CLI defaults to ~/Library/Android/sdk on
# macOS; honor an explicit ANDROID_HOME / ANDROID_SDK_ROOT if set.
ANDROID_HOME="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-${HOME}/Library/Android/sdk}}"
export ANDROID_HOME
export ANDROID_SDK_ROOT="${ANDROID_HOME}"

# gomobile finds the NDK under ${ANDROID_HOME}/ndk/<version>; pick the newest
# installed one unless ANDROID_NDK_HOME is already set.
if [[ -z "${ANDROID_NDK_HOME:-}" && -d "${ANDROID_HOME}/ndk" ]]; then
	# Use find rather than a glob: under `set -euo pipefail` an empty ndk
	# directory would make `ls -d .../*` exit non-zero and abort the script.
	ndk_dir="$(
		find "${ANDROID_HOME}/ndk" -mindepth 1 -maxdepth 1 -type d \
			2>/dev/null | sort -V | tail -1
	)"
	if [[ -n "${ndk_dir}" ]]; then
		export ANDROID_NDK_HOME="${ndk_dir}"
	fi
fi

build_android() {
	echo "==> building Android .aar -> ${BUILD_DIR}/android/Wavewalletdk.aar"
	mkdir -p "${BUILD_DIR}/android"
	gomobile bind \
		-target=android \
		-androidapi "${ANDROID_API}" \
		-javapkg=engineering.lightning.wavewalletdk \
		-tags="${ANDROID_TAGS}" \
		-ldflags="-extldflags '-Wl,-z,max-page-size=${ANDROID_MAX_PAGE_SIZE}'" \
		-v \
		-o "${BUILD_DIR}/android/Wavewalletdk.aar" \
		"${MOBILE_PKG}"
}

find_xcframework_slice() {
	local xcf="$1"
	local matches=()
	local path
	for path in "${xcf}"/*/Wavewalletdk.framework; do
		if [[ -d "${path}" ]]; then
			matches+=("${path}")
		fi
	done
	if [[ "${#matches[@]}" -ne 1 ]]; then
		echo "expected 1 Wavewalletdk.framework in ${xcf}, found ${#matches[@]}" >&2
		return 1
	fi
	printf '%s\n' "${matches[0]}"
}

bind_ios_target() {
	local target="$1"
	local out_dir="$2"
	echo "==> building iOS slice (${target})"
	mkdir -p "${out_dir}"
	gomobile bind \
		-target="${target}" \
		-tags="${MOBILE_TAGS}" \
		-v \
		-o "${out_dir}/Wavewalletdk.xcframework" \
		"${MOBILE_PKG}"
}

build_ios() {
	mkdir -p "${BUILD_DIR}/ios"
	local out_dir
	out_dir="$(cd "${BUILD_DIR}/ios" && pwd -P)"
	local out_xcf="${out_dir}/Wavewalletdk.xcframework"

	echo "==> building iOS .xcframework -> ${out_xcf}"

	# Resolve symlinks (such as /var -> /private/var on macOS) before
	# passing paths to xcodebuild -create-xcframework.
	local work_dir
	work_dir="$(mktemp -d "${TMPDIR:-/tmp}/wavewalletdk-ios.XXXXXX")"
	work_dir="$(cd "${work_dir}" && pwd -P)"
	TMP_DIRS+=("${work_dir}")

	bind_ios_target "${IOS_DEVICE_TARGET}" "${work_dir}/ios-arm64"
	local ios_fw
	ios_fw="$(find_xcframework_slice "${work_dir}/ios-arm64/Wavewalletdk.xcframework")"

	local sim_fws=()
	local sim_bins=()
	local target slug fw
	for target in "${IOS_SIM_TARGETS[@]}"; do
		slug="${target//\//-}"
		bind_ios_target "${target}" "${work_dir}/${slug}"
		fw="$(find_xcframework_slice "${work_dir}/${slug}/Wavewalletdk.xcframework")"
		sim_fws+=("${fw}")
		sim_bins+=("${fw}/Wavewalletdk")
	done

	local sim_fw="${work_dir}/simulator/Wavewalletdk.framework"
	mkdir -p "${work_dir}/simulator"
	cp -R "${sim_fws[0]}" "${sim_fw}"
	rm -f "${sim_fw}/Wavewalletdk"
	xcrun lipo -create "${sim_bins[@]}" -output "${sim_fw}/Wavewalletdk"

	rm -rf "${out_xcf}"
	xcodebuild -create-xcframework \
		-framework "${ios_fw}" \
		-framework "${sim_fw}" \
		-output "${out_xcf}"
}

target="${1:-android}"
case "${target}" in
android) build_android ;;
ios) build_ios ;;
all)
	build_android
	build_ios
	;;
*)
	echo "unknown target: ${target} (want android|ios|all)" >&2
	exit 1
	;;
esac

echo "==> done"
