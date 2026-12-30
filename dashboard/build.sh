#!/bin/sh
# Puts src/workshop.js and three.js into one file the page can load. Needs: npm i three esbuild @fontsource-variable/archivo
cd "$(dirname "$0")" && npx esbuild src/workshop.js --bundle --minify --format=esm --outfile=assets/workshop.js && cp node_modules/@fontsource-variable/archivo/files/archivo-latin-standard-normal.woff2 assets/archivo.woff2
