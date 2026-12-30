# Sourced on the Colab runtime in a repo's root before a `colab-run repo` job (see README.md):
# the repo's Node version, pnpm/npm/yarn installs from the lockfile (skipped when nothing changed),
# Playwright/Chrome paths and a generic git name.
_t=$(date +%s)
if [ -n "${COLAB_NODE_VERSION:-}" ]; then
    _d=/opt/node-$COLAB_NODE_VERSION
    if [ ! -x "$_d/bin/node" ]; then
        flock /tmp/node-install.lock bash -c "[ -x '$_d/bin/node' ] || { curl -fsSL https://nodejs.org/dist/$COLAB_NODE_VERSION/node-$COLAB_NODE_VERSION-linux-x64.tar.xz | tar -xJ -C /opt && mv /opt/node-$COLAB_NODE_VERSION-linux-x64 '$_d'; }"
    fi
    export PATH=$_d/bin:$PATH
    if [ -f pnpm-lock.yaml ]; then
        _pm=$("$_d/bin/node" -e 'try{const pm=JSON.parse(require("fs").readFileSync("package.json","utf8")).packageManager||"";if(pm.startsWith("pnpm@"))console.log(pm)}catch{}' 2>/dev/null || true)
        _want=${_pm#pnpm@}
        _have=$("$_d/bin/pnpm" -v 2>/dev/null || true)
        if [ ! -x "$_d/bin/pnpm" ] || { [ -n "$_want" ] && [ "$_have" != "$_want" ]; }; then
            flock /tmp/node-install.lock bash -c "
                export PATH='$_d/bin':\"\$PATH\" COREPACK_ENABLE_DOWNLOAD_PROMPT=0
                if [ -x '$_d/bin/corepack' ]; then
                    '$_d/bin/corepack' enable --install-directory '$_d/bin' >/dev/null 2>&1 || true
                    [ -z '$_pm' ] || '$_d/bin/corepack' prepare '$_pm' --activate >/dev/null 2>&1 || true
                else
                    '$_d/bin/npm' install -g --no-audit --no-fund --prefix '$_d' '${_pm:-pnpm}' >/tmp/colab-pnpm.log 2>&1
                fi
            " || { echo "[colab-run] pnpm setup failed:" >&2; tail -20 /tmp/colab-pnpm.log 2>&1 >&2 || true; return 219 2>/dev/null || exit 219; }
        fi
    fi
fi
export COREPACK_ENABLE_DOWNLOAD_PROMPT=0 CI=1
[ -z "${COLAB_NODE_OPTIONS:-}" ] || export NODE_OPTIONS="$COLAB_NODE_OPTIONS"
if [ -d /opt/pool/pw/node_modules/playwright-core ]; then
    export PLAYWRIGHT="${PLAYWRIGHT:-/opt/pool/pw/node_modules/playwright-core}"
    export NODE_PATH="/opt/pool/pw/node_modules${NODE_PATH:+:$NODE_PATH}"
fi
if [ -x /usr/bin/google-chrome ]; then
    export CHROME="${CHROME:-/usr/bin/google-chrome}"
    export PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH="${PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH:-/usr/bin/google-chrome}"
fi
git config --global user.name >/dev/null || git config --global user.name colab
git config --global user.email >/dev/null || git config --global user.email colab@local
_key=$({ printf '%s\n' "${COLAB_NODE_VERSION:-}"; cat pnpm-lock.yaml pnpm-workspace.yaml package-lock.json yarn.lock .npmrc .nvmrc package.json 2>/dev/null; } | sha1sum | cut -c1-16)
_npmrc=$(cat .npmrc 2>/dev/null | sha1sum | cut -c1-16)
if [ "$(cat node_modules/.colab-deps 2>/dev/null)" != "$_key" ]; then
    (
        flock 9
        [ "$(cat node_modules/.colab-deps 2>/dev/null)" = "$_key" ] && exit 0
        # a changed .npmrc (node-linker, hoisting) needs a clean install, or pnpm keeps the old layout
        [ "$(cat node_modules/.colab-npmrc 2>/dev/null)" = "$_npmrc" ] || rm -rf node_modules packages/*/node_modules apps/*/node_modules
        if [ -f pnpm-lock.yaml ]; then pnpm install --frozen-lockfile --reporter=append-only >/tmp/colab-install.log 2>&1
        elif [ -f package-lock.json ]; then npm ci --no-audit --no-fund >/tmp/colab-install.log 2>&1
        elif [ -f yarn.lock ]; then npx -y yarn install --frozen-lockfile >/tmp/colab-install.log 2>&1
        else exit 0; fi || { echo "[colab-run] install failed:" >&2; tail -30 /tmp/colab-install.log >&2; exit 219; }
        mkdir -p node_modules && echo "$_key" > node_modules/.colab-deps && echo "$_npmrc" > node_modules/.colab-npmrc
        echo "[colab-run] installed packages in $(( $(date +%s) - _t ))s" >&2
    ) 9>/tmp/colab-deps-$(pwd | sha1sum | cut -c1-8).lock || return 219 2>/dev/null || exit 219
fi
[ ! -d "$PWD/node_modules/.bin" ] || export PATH="$PWD/node_modules/.bin:$PATH"
# Keep Playwright's chromium-headless-shell cached in /opt/pw-browsers while the Colab VM is warm
# so vitest/Playwright browser tests work automatically without each job reinstalling it.
export PLAYWRIGHT_BROWSERS_PATH="${PLAYWRIGHT_BROWSERS_PATH:-/opt/pw-browsers}"
_pw_cli=""
for _cand in \
    "$PWD/node_modules/playwright-core/cli.js" \
    "$PWD"/apps/*/node_modules/playwright-core/cli.js \
    "$PWD"/packages/*/node_modules/playwright-core/cli.js \
    "$PWD"/node_modules/.pnpm/playwright-core@*/node_modules/playwright-core/cli.js; do
    if [ -f "$_cand" ]; then _pw_cli="$_cand"; break; fi
done
if [ -n "$_pw_cli" ]; then
    _pw_ver=$(node -e 'try{console.log(require(process.argv[1]).version||"")}catch{}' "$(dirname "$_pw_cli")/package.json" 2>/dev/null || true)
    _pw_stamp="$PLAYWRIGHT_BROWSERS_PATH/.installed-${_pw_ver:-any}"
    if [ ! -f "$_pw_stamp" ]; then
        flock /tmp/pw-browsers.lock bash -c "
            [ -f '$_pw_stamp' ] && exit 0
            mkdir -p '$PLAYWRIGHT_BROWSERS_PATH'
            if PLAYWRIGHT_BROWSERS_PATH='$PLAYWRIGHT_BROWSERS_PATH' node '$_pw_cli' install --with-deps chromium-headless-shell >/tmp/colab-pw.log 2>&1 ||
               PLAYWRIGHT_BROWSERS_PATH='$PLAYWRIGHT_BROWSERS_PATH' node '$_pw_cli' install chromium-headless-shell >/tmp/colab-pw.log 2>&1; then
                touch '$_pw_stamp'
            else
                echo '[colab-run] playwright browser install failed:' >&2
                tail -20 /tmp/colab-pw.log >&2 || true
            fi
        "
    fi
fi
unset _t _d _pm _want _have _key _npmrc _pw_cli _cand _pw_ver _pw_stamp
