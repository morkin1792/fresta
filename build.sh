#!/bin/sh
# Builds everything under a new version number: ./fresta, for the server and for
# Linux computers, and the Android app. The number is kept in the file VERSION and
# goes up with each build (0.1.4, 0.1.5...). ./build.sh 0.2.0 sets it.
set -e
cd "$(dirname "$0")"
./android/build.sh key # before the number goes up
old=$(cat VERSION)
version=${1:-${old%.*}.$((${old##*.} + 1))}
echo "$version" | grep -Eq '^[0-9]+\.[0-9]{1,3}\.[0-9]{1,3}$' || { echo "The version must look like 0.2.0" >&2; exit 1; }
echo "$version" >VERSION
CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags "-s -w" -o fresta .
./android/build.sh
echo "Built fresta $version."
