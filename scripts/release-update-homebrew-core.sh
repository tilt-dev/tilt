#!/bin/bash
#
# Updates the Tilt repo with the latest version info.
#
# Usage:
# scripts/release-update-homebrew-core.sh $VERSION
# where VERSION is of the form v0.1.0

set -euo pipefail

# Uses $GITHUB_TOKEN if set, otherwise the token from `gh auth login`.
# The token needs the `workflow` scope, because pushing a branch to your
# homebrew-core fork may include upstream changes to .github/workflows.
# To get one: gh auth login --scopes workflow
GITHUB_TOKEN="${GITHUB_TOKEN:-$(gh auth token 2>/dev/null || true)}"
if [[ "$GITHUB_TOKEN" == "" ]]; then
    echo "Missing GITHUB_TOKEN. Set it, or run: gh auth login --scopes workflow"
    exit 1
fi

SCOPES=$(curl -fsS -o /dev/null -D - -H "Authorization: Bearer $GITHUB_TOKEN" \
              https://api.github.com/user | tr -d '\r' | grep -i '^x-oauth-scopes:' || true)
if ! [[ "$SCOPES" =~ (^|[ ,:])workflow(,|$) ]]; then
    echo "GITHUB_TOKEN is missing the 'workflow' scope (${SCOPES:-no scopes found})."
    echo "Unset GITHUB_TOKEN to use your gh login, or run: gh auth login --scopes workflow"
    exit 1
fi

# NOTE(nicks): homebrew started giving the error:
# Error: No available formula with the name "tilt".
# This env variable seems to be how people on the internet are fixing it.
# https://github.com/orgs/Homebrew/discussions/4401
export HOMEBREW_NO_INSTALL_FROM_API=1

export HOMEBREW_GITHUB_API_TOKEN="$GITHUB_TOKEN"
VERSION=${1//v/}
VERSION_PATTERN="^[0-9]+\\.[0-9]+\\.[0-9]+$"
if ! [[ $VERSION =~ $VERSION_PATTERN ]]; then
    echo "Version did not match expected pattern. Actual: $VERSION"
    exit 1
fi

# send the brew team a PR to upgrade homebrew-core
brew bump-formula-pr --verbose --debug --no-browse --force \
     --version="$VERSION" --tag="v$VERSION" tilt
