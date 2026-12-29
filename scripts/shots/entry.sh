#!/bin/sh
# Runs inside the official playwright container (see run-shots.sh).
# The image bundles the browsers (/ms-playwright) but not the playwright npm
# package, so install the package matching the image tag into the cached /pw
# volume on first use, then run the shooter with NODE_PATH pointing at it.
set -e
: "${PW_VERSION:?PW_VERSION must be set (npm version matching the image tag)}"

if [ ! -d /pw/node_modules/playwright ]; then
	echo "installing playwright@$PW_VERSION into the /pw cache volume …"
	npm install --prefix /pw --no-audit --no-fund "playwright@$PW_VERSION"
fi

export NODE_PATH=/pw/node_modules
exec node /scripts/shoot.cjs
