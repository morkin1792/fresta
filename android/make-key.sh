#!/bin/sh
# Sets up the key that signs the published Android app. Android installs an
# update only if it is signed with the same key as the app already on the phone,
# so the key must never change and never be lost.
#
# This makes the key once and keeps it in a private repository of yours, fresta-key.
# It says what to do on GitHub's website, where the Build workflow gets a copy, and
# waits meanwhile. The builds on this computer use it too, from the file release.jks
# here, which git ignores. Run it again at any time (another computer, a deleted secret, a new
# repository): it takes the key from fresta-key instead of making another.
#
# Needs git, able to push to your GitHub account, and keytool (part of any JDK). Run
# it inside this repository, once it is on GitHub.
#
# ./android/make-key.sh ADDRESS keeps the key in the git repository at that address.
set -eu
cd "$(dirname "$0")"
umask 077
PATH="$PATH:$(pwd)/../.tools/jdk21/bin"
here=$(pwd)
command -v keytool >/dev/null || { echo "keytool is missing. Install a JDK first, for example the package default-jdk or jdk-openjdk." >&2; exit 1; }

# git@github.com:NAME/fresta.git or https://github.com/NAME/fresta.git
origin=$(git remote get-url origin 2>/dev/null) || origin=
repo=$(printf %s "$origin" | sed -nE 's#^.*github\.com[:/]+([^/]+/[^/]+)$#\1#p' | sed 's#\.git$##')
if [ -z "$repo" ]; then
    cat >&2 <<'END'
This copy of the code is not on your GitHub yet. First:

  1. Open https://github.com/new?name=fresta and create the repository, with nothing in it.
  2. Here, with your GitHub name in place of NAME:
       git remote add origin git@github.com:NAME/fresta.git
       git push -u origin main

Then run this again.
END
    exit 1
fi
owner=${repo%/*}
keys=${1:-$(printf %s "$origin" | sed -E "s#$repo(\\.git)?\$#$owner/fresta-key.git#")}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
enter() { printf '\n%s' "$1"; read -r _; }

echo "--- Step 1 of 2: a private place for the key ---"
if ! git clone -q "$keys" "$tmp/keys" 2>/dev/null; then
    cat <<END

Create the repository fresta-key on GitHub. This link fills the form in:

  https://github.com/new?owner=$owner&name=fresta-key&visibility=private&description=The+key+that+signs+my+Android+app

Leave it "Private", add nothing to it, and press "Create repository".
END
    enter "Press Enter when it is there: "
    git clone -q "$keys" "$tmp/keys" || { echo "Cannot open $keys. Is it created, and can git use your GitHub account?" >&2; exit 1; }
fi
# Asked as a stranger, without this computer's logins.
if [ -z "${1:-}" ] && HOME=$tmp GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_TERMINAL_PROMPT=0 GIT_ASKPASS=true \
    git ls-remote "https://github.com/$owner/fresta-key.git" >/dev/null 2>&1; then
    echo "fresta-key is public: whoever has the key can sign updates for your users. Make it private first, at the bottom of https://github.com/$owner/fresta-key/settings" >&2
    exit 1
fi

file=KEYSTORE_BASE64.txt
if [ -s "$tmp/keys/$file" ]; then
    echo "Using the key that is kept there."
else
    # The password is no secret, see app/build.gradle.kts.
    keytool -genkeypair -keystore "$tmp/release.jks" -storepass fresta -alias fresta \
        -keyalg RSA -keysize 4096 -validity 10000 -dname CN=fresta 2>/dev/null
    base64 <"$tmp/release.jks" | tr -d '\n' >"$tmp/keys/$file"
    cd "$tmp/keys"
    git add "$file"
    git -c user.name=fresta -c user.email=fresta@localhost -c commit.gpgsign=false commit -qm "Add the signing key"
    # Never by force: a key that got there meanwhile stays, and this one is refused.
    git push -q origin HEAD
    echo "Made the key and put it there."
fi

# For the builds here. One that is not in fresta-key may be the only copy of another key.
base64 -d <"$tmp/keys/$file" >"$tmp/here.jks"
if [ -e "$here/release.jks" ] && ! cmp -s "$tmp/here.jks" "$here/release.jks"; then
    echo "android/release.jks is another key than the one in fresta-key. Move it away, then run this again." >&2
    exit 1
fi
cp "$tmp/here.jks" "$here/release.jks"
echo "Builds on this computer use it from now on (android/release.jks: give it to nobody)."

page=https://github.com/$owner/fresta-key/blob/$(git -C "$tmp/keys" symbolic-ref --short HEAD)/$file
[ -z "${1:-}" ] || page="$file in $keys"

cat <<END

--- Step 2 of 2: a copy for the Build workflow ---

  1. Open  $page
     and press the button "Copy raw file", above the text on the right.
  2. Open  https://github.com/$repo/settings/secrets/actions/new
     Name:    KEYSTORE_BASE64
     Secret:  paste it
     and press "Add secret". (Already there from an earlier run? Then leave it.)

After that, every push with a new number in the file VERSION publishes a release.
To publish the one that is there now:

  https://github.com/$repo/actions/workflows/build.yml  >  Run workflow
END
