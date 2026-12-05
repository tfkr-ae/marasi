#!/bin/sh
# Runs one part of the race tests. CI, Nightly and Release run the three
# parts as separate jobs: the root package (the proxy engine) and service,
# the two slowest under the race detector, each have a runner to themselves,
# and rest is every other package. Run together in one job they share the
# runner's CPUs, each takes two to three times as long, and the root package
# can run past its -timeout, which applies to each package's test binary.
#
#   scripts/test-race.sh proxy|service|rest
set -eu

if [ "$#" -ne 1 ]; then
	echo "usage: $0 proxy|service|rest" >&2
	exit 2
fi

root=$(go list .)
service=$(go list ./service)
case "$1" in
proxy) packages=$root ;;
service) packages=$service ;;
rest) packages=$(go list ./... | grep -vxF -e "$root" -e "$service") ;;
*)
	echo "usage: $0 proxy|service|rest" >&2
	exit 2
	;;
esac

# $packages is a list of import paths, split on purpose.
# shellcheck disable=SC2086
exec go test -v -race -timeout 20m $packages
