#!/bin/sh
# Runs one part of the race tests. CI, Nightly and Release run the four
# parts as separate jobs: the root package (the proxy engine), service,
# and db, the three slowest under the race detector, each have a runner to
# themselves, and rest is every other package. Run together in one job they
# share the runner's CPUs, each takes two to three times as long, and the
# slowest package can run past its -timeout, which applies to each package's
# test binary.
#
#   scripts/test-race.sh proxy|service|db|rest
set -eu

if [ "$#" -ne 1 ]; then
	echo "usage: $0 proxy|service|db|rest" >&2
	exit 2
fi

root=$(go list .)
service=$(go list ./service)
db=$(go list ./db)
case "$1" in
proxy) packages=$root ;;
service) packages=$service ;;
db) packages=$db ;;
rest) packages=$(go list ./... | grep -vxF -e "$root" -e "$service" -e "$db") ;;
*)
	echo "usage: $0 proxy|service|db|rest" >&2
	exit 2
	;;
esac

# $packages is a list of import paths, split on purpose.
# shellcheck disable=SC2086
exec go test -v -race -timeout 20m $packages
