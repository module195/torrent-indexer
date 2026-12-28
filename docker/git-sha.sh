#!/bin/sh
# Prints the 7-character commit of the source tree in the current directory,
# for the Dockerfile to put in the binary: $1 (the GIT_SHA build argument) when
# it is a commit, else what git says, else what .git holds (git refused to run
# or is missing), else "unknown".
short() {
	case $1 in
	*[!0-9a-fA-F]*) return 1 ;;
	???????*) printf '%.7s\n' "$1" ;;
	*) return 1 ;;
	esac
}

short "$1" && exit
short "$(git rev-parse --short=7 HEAD 2>/dev/null)" && exit

head=$(cat .git/HEAD 2>/dev/null)
case $head in
"ref: "*)
	ref=${head#ref: }
	head=$(cat ".git/$ref" 2>/dev/null) ||
		head=$(awk -v ref="$ref" '$2 == ref { print $1 }' .git/packed-refs 2>/dev/null)
	;;
esac
short "$head" || echo unknown
