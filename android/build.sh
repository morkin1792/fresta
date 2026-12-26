#!/bin/sh
# Builds the Android app: the Go tunnel as an AAR (gomobile), then the APK.
#
# Needs: Go, the Android SDK with an NDK, a JDK 17-21, and Gradle 8.13+.
# Paths come from the environment, with defaults for a toolchain kept in
# ../.tools (jdk21/, gradle-*/) and the SDK in ~/Android/Sdk.
#
# The APK is signed with the key in release.jks here, or in the file that KEYSTORE
# names: the same as the published app's, see make-key.sh. Without the key nothing is
# built. UNSIGNED=1 builds without it, to see whether the code compiles: Android does
# not install such an app.
#
# It gets the version in ../VERSION; ../build.sh raises that first, so use that one for
# an app that will be installed. "build.sh key" only looks whether the key is there.
set -e
cd "$(dirname "$0")"
if [ ! -s "${KEYSTORE:-release.jks}" ] && [ -z "$UNSIGNED" ]; then
    cat >&2 <<'END'
The key that signs the Android app is missing, so nothing was built. Run this once:

  ./android/make-key.sh

It gets your key from your private repository fresta-key, or makes one if you have none.
END
    exit 1
fi
[ "$1" != key ] || exit 0
root=$(cd .. && pwd)

export ANDROID_HOME=${ANDROID_HOME:-$HOME/Android/Sdk}
export ANDROID_NDK_HOME=${ANDROID_NDK_HOME:-$(ls -d "$ANDROID_HOME"/ndk/* | sort -V | tail -1)}
[ -d "$root/.tools/jdk21" ] && export JAVA_HOME=${JAVA_HOME:-$root/.tools/jdk21}
gradle=${GRADLE:-$(ls -d "$root"/.tools/gradle-*/bin/gradle 2>/dev/null | tail -1)}
gradle=${gradle:-gradle}
export PATH="${JAVA_HOME:+$JAVA_HOME/bin:}$(go env GOPATH)/bin:$PATH"
export GOFLAGS=-buildvcs=false

command -v gomobile >/dev/null || go install golang.org/x/mobile/cmd/gomobile golang.org/x/mobile/cmd/gobind
mkdir -p app/libs # not in git, and gomobile does not make it
(cd "$root" && gomobile bind -target=android/arm64,android/arm -androidapi 26 \
    -javapkg app.fresta.core -ldflags="-s -w" -o android/app/libs/core.aar ./mobile)

echo "sdk.dir=$ANDROID_HOME" > local.properties
"$gradle" --no-daemon -q assembleRelease
ls -la app/build/outputs/apk/release/*.apk
