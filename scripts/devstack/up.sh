#!/usr/bin/env bash
#
# Bring up a single-node devstack for koc's functional tests.
#
# One script for both places the suite runs: a disposable VM on a developer's
# own server, and a GitHub-hosted runner in the nightly workflow. Keeping the
# bring-up here (rather than in a composite action) means a config that stacks
# locally is byte-for-byte the config CI runs.
#
#   scripts/devstack/up.sh --series <zed|caracal|epoxy|latest|YYYY.N> \
#       [--features core,net,dns,ironic,keymanager,lb[,-swift][,-bgpvpn][,-taas][,-vpnaas]] \
#       [--refs-file FILE] [--git-base URL] [--pip-index URL] \
#       [--public-range CIDR] [--public-interface IF|MAC] [--public-gateway IP] \
#       [--floating-pool START,END] [--volume-size SIZE] [--host-ip IP] [--tls] \
#       [--dest DIR] [--log-dir DIR] [--devstack-dir DIR] [--dry-run]
#
# Features (keystone + neutron are always on):
#   core  nova, glance, cinder (+ backup to swift), placement, swift + s3api
#   net   neutron's own devstack plugin (qos, trunk, segments, port forwarding,
#         ...) plus neutron-dynamic-routing, networking-bgpvpn, neutron-vpnaas,
#         neutron-fwaas and tap-as-a-service
#   dns   designate (bind9 backend); with "net" also neutron's dns integration
#   ironic  ironic's API and conductor with the fake-hardware type only: no
#         VMs, no deploy ramdisk, no inspector. koc's baremetal tests enroll
#         their own fake nodes, so the API is all they need.
#   keymanager  barbican with its default simple_crypto backend: secrets,
#         containers, orders, consumers and ACLs, all served from the database
#   lb    octavia with the OVN provider as its only and default provider: the
#         API, housekeeping and driver agent, no amphora, no worker, no health
#         manager (so no VMs and no amphora image). Needs "core" and a series
#         on the OVN backend (2025.1 or newer).
#
# Exclusions, written "-<name>" in the same list, drop one part of a feature
# and the tests that need it (they are recorded as KOC_FT_EXCLUDE):
#   -swift   with core: no swift, no s3api, no cinder backup (it backs up to
#            swift), no S3 credentials in functional.env
#   -bgpvpn  with net: no networking-bgpvpn
#   -taas    with net: no tap-as-a-service
#   -vpnaas  with net: no neutron-vpnaas, and under OVN no q-ovn-vpn-agent
#
# Neutron backend by series: ML2/OVS through 2024.1, where fwaas, vpnaas and
# bgp dynamic routing need the L3 agent; ML2/OVN, devstack's default, from
# 2025.1, where vpnaas and fwaas ship OVN drivers. That covers both backends
# the fleet runs.
#
# Inputs. Each flag has an environment twin; the flag wins. Nothing here is
# required: without them the config is the one this script always wrote.
#   --git-base URL        GIT_BASE        where openstack/<project> is cloned
#                                         from (default https://github.com)
#   --refs-file FILE      REFS_FILE       per-project repository and ref
#                                         overrides, see below
#   --pip-index URL       PIP_INDEX       python package index for the whole run
#   --public-range CIDR   PUBLIC_RANGE    devstack's FLOATING_RANGE
#   --public-interface IF|MAC
#                         PUBLIC_INTERFACE  a NIC (name, or its MAC, resolved on
#                                         this host) devstack puts into br-ex.
#                                         It makes the public network a flat
#                                         provider network on the "public"
#                                         physical network, mapped to br-ex for
#                                         OVN and OVS alike. Needs --public-range.
#   --public-gateway IP   PUBLIC_GATEWAY  the public subnet's gateway: an address
#                                         that something else (the tenant
#                                         router) owns; br-ex never gets it,
#                                         see "Public gateway" below.
#   --floating-pool START,END
#                         FLOATING_POOL   the floating IP allocation pool
#                                         (Q_FLOATING_ALLOCATION_POOL)
#   --volume-size SIZE    VOLUME_SIZE     cinder's backing file (default 10G)
#   --host-ip IP          HOST_IP         devstack's HOST_IP
#   --tls                 TLS_PROXY=true  serve every API over https: devstack's
#                                         own tls-proxy (a private CA made on
#                                         this host, an Apache TLS front end on
#                                         443, an https catalog). Off by
#                                         default; the config is then byte for
#                                         byte the one written without it. The
#                                         server certificate names this host and
#                                         HOST_IP (devstack's SERVICE_HOST), so
#                                         pass --host-ip as the address the
#                                         clients use. The CA bundle is
#                                         <dest>/data/ca-bundle.pem (OS_CACERT in
#                                         openrc.env, "ca_bundle" in
#                                         bringup.json); hand it to clients that
#                                         verify the certificate.
#                         LIBS_FROM_GIT   libraries installed from git, passed
#                                         through (comma separated)
#                         LIBVIRT_TYPE    default: unset (devstack's kvm) when
#                                         $KVM_DEVICE (/dev/kvm) exists, else qemu
#                         DEVSTACK_ADMIN_PASSWORD, DEVSTACK_DATABASE_PASSWORD,
#                         DEVSTACK_RABBIT_PASSWORD, DEVSTACK_SERVICE_PASSWORD,
#                         DEVSTACK_SWIFT_HASH
#                                         devstack's throwaway defaults when
#                                         unset; letters, digits and ._+- only
#
# Public gateway. By default devstack adds the subnet gateway to br-ex
# ("ip addr add <gw>/<len> dev br-ex"), which clashes with a router that
# already owns it (ARP flapping). With --public-interface up.sh sets
# Q_ASSIGN_GATEWAY_TO_PUBLIC_BRIDGE=False, so br-ex carries no address.
#
# Refs file: one project per line, either form, "#" starts a comment line:
#   nova=https://git.example.org/forks/nova@my-branch
#   neutron: "https://git.example.org/forks/neutron@0123...(40 hex)"
# The part after the last "@" is a branch, a tag, a refs/ ref or a full commit
# SHA; the part before it is the repository URL. The file is parsed as data,
# never sourced. A name is devstack, requirements, one of devstack's own
# projects, a plugin of an enabled feature, or a library named in
# LIBS_FROM_GIT (its repository and branch are written under the variable
# names devstack's stackrc uses for it). An override that cannot be fetched
# stops the run. Projects without an entry resolve as before: stable/<series>,
# else unmaintained/<series>, else <series>-eol, under --git-base. Entries for
# projects this run does not use are reported and ignored.
#
# Outputs, all under --log-dir:
#   stack.sh.log       devstack's own log (ends with its component timing table)
#   local.conf         the configuration used; repository credentials and
#                      passwords taken from the environment are replaced by
#                      <redacted> (the exact file is $DEVSTACK_DIR/local.conf,
#                      mode 0600)
#   refs.txt           one line per cloned project, sorted: "<project> <ref>
#                      <commit>": devstack, its core projects, every plugin and
#                      every library with an override; the commit is what the
#                      ref pointed at, and after stack.sh what the clone has
#                      checked out. Repository URLs are never written to it.
#   bringup.json       series, backend, refs, host, durations, peak RAM, disk used, result
#   functional.env     OS_CLOUD, S3 credentials and fixture names for the tests
#   openrc.env         the OS_* devstack's `openrc admin admin` exports, resolved,
#                      so the tests can run koc from an openrc instead of clouds.yaml
#
# The GitHub-runner workarounds (--gha, automatic when GITHUB_ACTIONS=true) are
# adapted from gophercloud/devstack-action v0.19 (Apache-2.0,
# https://github.com/gophercloud/devstack-action). A fresh VM does not need them.
#
# Every password below is devstack's throwaway default for a disposable node
# unless the environment supplies one.

set -euo pipefail

GIT_BASE=${GIT_BASE:-https://github.com}
SERIES=""
FEATURES="core,net,dns,ironic,keymanager"
DEST=${DEST:-/opt/stack}
LOG_DIR=${LOG_DIR:-$PWD/devstack-logs}
DEVSTACK_DIR=${DEVSTACK_DIR:-$PWD/devstack}
DRY_RUN=false
GHA=${GITHUB_ACTIONS:-false}
REFS_FILE=${REFS_FILE:-}
PIP_INDEX=${PIP_INDEX:-}
PUBLIC_RANGE=${PUBLIC_RANGE:-}
PUBLIC_INTERFACE=${PUBLIC_INTERFACE:-}
PUBLIC_GATEWAY=${PUBLIC_GATEWAY:-}
FLOATING_POOL=${FLOATING_POOL:-}
SYSFS_NET=${SYSFS_NET:-/sys/class/net}
VOLUME_SIZE=${VOLUME_SIZE:-}
HOST_IP=${HOST_IP:-}
TLS_PROXY=${TLS_PROXY:-false}
LIBS_FROM_GIT=${LIBS_FROM_GIT:-}
LIBVIRT_TYPE=${LIBVIRT_TYPE:-}
KVM_DEVICE=${KVM_DEVICE:-/dev/kvm}
OS_RELEASE_FILE=${OS_RELEASE_FILE:-/etc/os-release}
# Throwaway defaults; see the header.
ADMIN_PW=${DEVSTACK_ADMIN_PASSWORD:-secret}
DATABASE_PW=${DEVSTACK_DATABASE_PASSWORD:-root}
RABBIT_PW=${DEVSTACK_RABBIT_PASSWORD:-secret}
SERVICE_PW=${DEVSTACK_SERVICE_PASSWORD:-secret}
SWIFT_HASH_VALUE=${DEVSTACK_SWIFT_HASH:-1234123412341234}
# A missing credential must fail the run, not wait for a prompt nobody sees.
export GIT_TERMINAL_PROMPT=0

usage() { awk 'NR > 2 && /^#/ {sub(/^# ?/, ""); print; next} NR > 2 {exit}' "$0"; }
die() {
    echo "up.sh: $*" >&2
    exit 2
}

# Input checks. A value ends up in a file bash sources, so it is matched
# against what it may contain, and a rejected value is never echoed (it can be
# a URL with credentials or a password).
RE_URL='^[A-Za-z][A-Za-z0-9+.-]*://[A-Za-z0-9._~:@%+/-]*$'
RE_REPO_URL='^([A-Za-z][A-Za-z0-9+.-]*://[^/]*/.+|/.+)$'
RE_REF='^[A-Za-z0-9][A-Za-z0-9._/+-]*$'
RE_WORD='^[A-Za-z0-9._+-]+$'
need() { # need <what> <value> <regex>
    [[ $2 =~ $3 ]] || die "invalid $1"
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        --gha | --dry-run | -h | --help) ;;
        *) [[ $# -ge 2 ]] || die "$1 needs a value" ;;
    esac
    case "$1" in
        --series)
            SERIES=$2
            shift 2
            ;;
        --features)
            FEATURES=$2
            shift 2
            ;;
        --dest)
            DEST=$2
            shift 2
            ;;
        --log-dir)
            LOG_DIR=$2
            shift 2
            ;;
        --devstack-dir)
            DEVSTACK_DIR=$2
            shift 2
            ;;
        --refs-file)
            REFS_FILE=$2
            shift 2
            ;;
        --git-base)
            GIT_BASE=$2
            shift 2
            ;;
        --pip-index)
            PIP_INDEX=$2
            shift 2
            ;;
        --public-range)
            PUBLIC_RANGE=$2
            shift 2
            ;;
        --public-interface)
            PUBLIC_INTERFACE=$2
            shift 2
            ;;
        --public-gateway)
            PUBLIC_GATEWAY=$2
            shift 2
            ;;
        --floating-pool)
            FLOATING_POOL=$2
            shift 2
            ;;
        --volume-size)
            VOLUME_SIZE=$2
            shift 2
            ;;
        --host-ip)
            HOST_IP=$2
            shift 2
            ;;
        --tls)
            TLS_PROXY=true
            shift
            ;;
        --gha)
            GHA=true
            shift
            ;;
        --dry-run)
            DRY_RUN=true
            shift
            ;;
        -h | --help)
            usage
            exit 0
            ;;
        *) die "unknown argument: $1 (see --help)" ;;
    esac
done
[[ -n "$SERIES" ]] || die "--series is required"
$DRY_RUN || [[ $EUID -ne 0 ]] || die "devstack refuses to run as root; run as a user with passwordless sudo (devstack's tools/create-stack-user.sh)"

need "--git-base / GIT_BASE" "$GIT_BASE" "$RE_URL"
if [[ -n $PIP_INDEX ]]; then need "--pip-index / PIP_INDEX" "$PIP_INDEX" '^https?://[A-Za-z0-9._~:@%+/-]+$'; fi
if [[ -n $PUBLIC_RANGE ]]; then need "--public-range / PUBLIC_RANGE" "$PUBLIC_RANGE" '^[0-9]{1,3}(\.[0-9]{1,3}){3}/[0-9]{1,2}$'; fi
RE_IP='^[0-9]{1,3}(\.[0-9]{1,3}){3}$'
RE_MAC='^([0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}$'
if [[ -n $PUBLIC_INTERFACE ]]; then
    [[ $PUBLIC_INTERFACE =~ $RE_MAC || $PUBLIC_INTERFACE =~ ^[A-Za-z][A-Za-z0-9_.-]{0,14}$ ]] || die "invalid --public-interface / PUBLIC_INTERFACE"
    [[ -n $PUBLIC_RANGE ]] || die "--public-interface needs --public-range"
fi
if [[ -n $PUBLIC_GATEWAY ]]; then need "--public-gateway / PUBLIC_GATEWAY" "$PUBLIC_GATEWAY" "$RE_IP"; fi
if [[ -n $FLOATING_POOL ]]; then need "--floating-pool / FLOATING_POOL" "$FLOATING_POOL" '^[0-9]{1,3}(\.[0-9]{1,3}){3},[0-9]{1,3}(\.[0-9]{1,3}){3}$'; fi
if [[ -n $VOLUME_SIZE ]]; then need "--volume-size / VOLUME_SIZE" "$VOLUME_SIZE" '^[1-9][0-9]*[KMGT]?$'; fi
if [[ -n $HOST_IP ]]; then need "--host-ip / HOST_IP" "$HOST_IP" '^[0-9]{1,3}(\.[0-9]{1,3}){3}$'; fi
need "TLS_PROXY" "$TLS_PROXY" '^(true|false)$'
if [[ -n $LIBS_FROM_GIT ]]; then need "LIBS_FROM_GIT" "$LIBS_FROM_GIT" '^[A-Za-z0-9._-]+(,[A-Za-z0-9._-]+)*$'; fi
if [[ -n $LIBVIRT_TYPE ]]; then need "LIBVIRT_TYPE" "$LIBVIRT_TYPE" '^(kvm|qemu|lxc|parallels)$'; fi
need "DEVSTACK_ADMIN_PASSWORD" "$ADMIN_PW" "$RE_WORD"
need "DEVSTACK_DATABASE_PASSWORD" "$DATABASE_PW" "$RE_WORD"
need "DEVSTACK_RABBIT_PASSWORD" "$RABBIT_PW" "$RE_WORD"
need "DEVSTACK_SERVICE_PASSWORD" "$SERVICE_PW" "$RE_WORD"
need "DEVSTACK_SWIFT_HASH" "$SWIFT_HASH_VALUE" "$RE_WORD"

# --- features and exclusions ---------------------------------------------------

join_csv() {
    local IFS=,
    echo "$*"
}
KNOWN_FEATURES=" core net dns ironic keymanager lb "
KNOWN_EXCLUSIONS=" swift bgpvpn taas vpnaas "
EXCLUDE=""
parse_features() {
    local item items=() keep=() drop=()
    IFS=, read -ra items <<<"$FEATURES"
    for item in ${items[@]+"${items[@]}"}; do
        if [[ $item == -* ]]; then
            [[ $KNOWN_EXCLUSIONS == *" ${item#-} "* ]] || die "unknown exclusion: $item (swift, bgpvpn, taas, vpnaas)"
            drop+=("${item#-}")
        else
            [[ $KNOWN_FEATURES == *" $item "* ]] || die "unknown feature: $item (core, net, dns, ironic, keymanager, lb)"
            keep+=("$item")
        fi
    done
    FEATURES=$(join_csv ${keep[@]+"${keep[@]}"})
    EXCLUDE=$(join_csv ${drop[@]+"${drop[@]}"})
}
parse_features

has_feature() { [[ ",$FEATURES," == *",$1,"* ]]; }
excluded() { [[ ",$EXCLUDE," == *",$1,"* ]]; }
# Swift, its S3 API and the cinder backup that stores into it.
has_swift() { has_feature core && ! excluded swift; }
if excluded swift && ! has_feature core; then echo "up.sh: warning: -swift has no effect without core" >&2; fi
if { excluded bgpvpn || excluded taas || excluded vpnaas; } && ! has_feature net; then echo "up.sh: warning: -bgpvpn, -taas and -vpnaas have no effect without net" >&2; fi

# --- series → release name and the devstack branch it lives on -------------

# Release names map to the series number OpenStack's branches are named after.
# Zed predates numbered series, so its branches are literally ".../zed".
case "$SERIES" in
    zed | 2022.2) SERIES=zed ;;
    caracal) SERIES=2024.1 ;;
    epoxy) SERIES=2025.1 ;;
    flamingo) SERIES=2025.2 ;;
    gazpacho) SERIES=2026.1 ;;
    hibiscus) SERIES=2026.2 ;;
    latest)
        # The newest stable branch devstack carries. A branch is cut at RC1, a
        # few weeks before the release date, so "latest" is the newest release
        # or its release candidate — never master.
        SERIES=$(git ls-remote --heads "$GIT_BASE/openstack/devstack" 'stable/*' |
            sed -n 's#.*refs/heads/stable/\([0-9][0-9]*\.[0-9]\)$#\1#p' | sort -V | tail -1)
        [[ -n "$SERIES" ]] || die "could not resolve the latest stable devstack branch"
        ;;
    [0-9][0-9][0-9][0-9].[12]) ;;
    *) die "unknown series: $SERIES" ;;
esac

# --- host checks -------------------------------------------------------------

if [[ -r $OS_RELEASE_FILE ]]; then
    # shellcheck disable=SC1090
    . "$OS_RELEASE_FILE"
elif ! $DRY_RUN; then
    die "cannot read $OS_RELEASE_FILE"
fi
case "$SERIES" in
    zed | 2024.1) WANT_UBUNTU="22.04" ;; # devstack: jammy only (zed also focal)
    2025.1) WANT_UBUNTU="22.04 24.04" ;; # jammy|noble
    *) WANT_UBUNTU="24.04" ;;            # 2026.x: noble (2026.2 also resolute)
esac
if [[ "${ID:-}" != ubuntu || " $WANT_UBUNTU " != *" ${VERSION_ID:-} "* ]]; then
    msg="series $SERIES wants Ubuntu $WANT_UBUNTU, this host is ${PRETTY_NAME:-unknown}"
    if $DRY_RUN; then echo "up.sh: warning: $msg" >&2; else die "$msg"; fi
fi

# Neutron backend (see the header): OVS before 2025.1, OVN from it.
if [[ "$SERIES" == zed || "$(printf '%s\n' "$SERIES" 2025.1 | sort -V | head -1)" != 2025.1 ]]; then
    BACKEND=ovs
else
    BACKEND=ovn
fi
if has_feature lb; then
    [[ $BACKEND == ovn ]] || die "feature lb needs the OVN backend (series 2025.1 or newer), this is $SERIES on $BACKEND"
    has_feature core || die "feature lb needs core"
fi

# --- scratch space, redaction ------------------------------------------------

mkdir -p "$LOG_DIR"
SCRATCH=$(mktemp -d "$LOG_DIR/.up.XXXXXX")
SAMPLER=""
# shellcheck disable=SC2329
cleanup() {
    if [[ -n $SAMPLER ]]; then kill "$SAMPLER" 2>/dev/null || true; fi
    rm -rf "$SCRATCH"
}
trap cleanup EXIT

# redact: stdin → stdout without repository credentials ("://user:token@") and
# without the values the environment supplied for passwords.
redact() {
    local args=(-E -e 's#(://)[^/@[:space:]]*@#\1***@#g')
    [[ -z ${DEVSTACK_ADMIN_PASSWORD:-} ]] || args+=(-e 's/^ADMIN_PASSWORD=.*/ADMIN_PASSWORD=<redacted>/')
    [[ -z ${DEVSTACK_DATABASE_PASSWORD:-} ]] || args+=(-e 's/^DATABASE_PASSWORD=.*/DATABASE_PASSWORD=<redacted>/')
    [[ -z ${DEVSTACK_RABBIT_PASSWORD:-} ]] || args+=(-e 's/^RABBIT_PASSWORD=.*/RABBIT_PASSWORD=<redacted>/')
    [[ -z ${DEVSTACK_SERVICE_PASSWORD:-} ]] || args+=(-e 's/^SERVICE_PASSWORD=.*/SERVICE_PASSWORD=<redacted>/' -e 's/^password = .*/password = <redacted>/')
    [[ -z ${DEVSTACK_SWIFT_HASH:-} ]] || args+=(-e 's/^SWIFT_HASH=.*/SWIFT_HASH=<redacted>/')
    sed "${args[@]}"
}

# --- refs: overrides and the resolver ---------------------------------------

declare -A OVR_URL=() OVR_REF=()
# parse_refs_file <file>: fills OVR_URL/OVR_REF. The file is data: every line
# is matched, none is evaluated, and what a line may contain is narrow because
# it ends up in local.conf.
parse_refs_file() {
    local file=$1 line n=0 key val url ref
    [[ -f $file && -r $file ]] || die "refs file is not a readable file"
    while IFS= read -r line || [[ -n $line ]]; do
        n=$((n + 1))
        line=${line%$'\r'}
        [[ $line =~ ^[[:space:]]*(#.*)?$ ]] && continue
        [[ $line =~ ^[[:space:]]*([A-Za-z0-9][A-Za-z0-9._-]*)[[:space:]]*[=:][[:space:]]*(.+)$ ]] ||
            die "refs file line $n: expected project=url@ref or project: \"url@ref\""
        key=${BASH_REMATCH[1]}
        val=${BASH_REMATCH[2]}
        if [[ $val =~ ^\"([^\"]*)\"[[:space:]]*(#.*)?$ || $val =~ ^\'([^\']*)\'[[:space:]]*(#.*)?$ ]]; then
            val=${BASH_REMATCH[1]}
        else
            val=${val%%[[:space:]]#*}
            val=${val%"${val##*[![:space:]]}"}
        fi
        [[ $val == *@* ]] || die "refs file line $n ($key): expected url@ref"
        url=${val%@*}
        ref=${val##*@}
        [[ $url =~ $RE_REPO_URL && $url =~ ^[A-Za-z0-9._~:@%+/-]+$ ]] || die "refs file line $n ($key): invalid repository URL (characters, or no path before @ref)"
        [[ $ref =~ $RE_REF ]] || die "refs file line $n ($key): invalid ref"
        [[ -z ${OVR_REF[$key]:-} ]] || die "refs file line $n: $key is listed twice"
        OVR_URL[$key]=$url
        OVR_REF[$key]=$ref
    done <"$file"
}
if [[ -n $REFS_FILE ]]; then parse_refs_file "$REFS_FILE"; fi

declare -A REFS=() SHAS=() URLS=()

# lsr <git ls-remote args>: the refs on stdout; on failure one redacted line.
lsr() {
    git ls-remote "$@" 2>"$SCRATCH/err" && return 0
    echo "up.sh: git ls-remote failed: $(head -1 "$SCRATCH/err" | redact)" >&2
    return 1
}
# pick_sha <listing> <full refname>: the commit a ref names (a tag's peeled one).
pick_sha() {
    awk -v n="$2" -v p="$2^{}" '$2 == p {peeled = $1} $2 == n {plain = $1} END {print (peeled != "" ? peeled : plain)}' <<<"$1"
}
# probe_sha <url> <sha>: fetch one commit by its full SHA, to prove it exists.
probe_sha() {
    local d=$SCRATCH/probe
    rm -rf "$d"
    git init -q "$d" &&
        git -C "$d" fetch -q --depth 1 "$1" "$2" 2>"$SCRATCH/err" &&
        git -C "$d" rev-parse FETCH_HEAD
}

# resolve <project>: set REFS, SHAS and URLS for it. Runs in the main shell
# (not a command substitution), so a failed lookup ends the run and the result
# is kept. An explicit override is used or the run stops; no override resolves
# the way a series does: a series moves stable/S → unmaintained/S → S-eol over
# its life, and each project moves on its own schedule (on Zed, octavia/fwaas/
# vpnaas are already -eol while nova is still unmaintained), so resolve each
# one rather than hard-coding a table that goes stale the day a branch is
# renamed.
resolve() {
    local p=$1 url ref refs sha=""
    [[ -z ${REFS[$p]:-} ]] || return 0
    if [[ -n ${OVR_REF[$p]:-} ]]; then
        url=${OVR_URL[$p]}
        ref=${OVR_REF[$p]}
        if [[ $ref == refs/* ]]; then
            refs=$(lsr "$url" "$ref") || die "$p: cannot read the repository of its refs-file entry"
            sha=$(pick_sha "$refs" "$ref")
        else
            refs=$(lsr --heads --tags "$url") || die "$p: cannot read the repository of its refs-file entry"
            sha=$(pick_sha "$refs" "refs/heads/$ref")
            [[ -n $sha ]] || sha=$(pick_sha "$refs" "refs/tags/$ref")
            if [[ -z $sha && $ref =~ ^[0-9a-f]{40}$ ]]; then
                sha=$(probe_sha "$url" "$ref") || die "$p: commit $ref cannot be fetched from its repository"
            fi
        fi
        [[ -n $sha ]] || die "$p: ref $ref not found in its refs-file repository (a commit needs its full 40-digit SHA)"
        REFS[$p]=$ref URLS[$p]=$url SHAS[$p]=$sha
        return 0
    fi
    url=$GIT_BASE/openstack/$p
    refs=$(lsr --heads --tags "$url") || die "git ls-remote failed for $p"
    for ref in "refs/heads/stable/$SERIES" "refs/heads/unmaintained/$SERIES" "refs/tags/$SERIES-eol"; do
        sha=$(pick_sha "$refs" "$ref")
        if [[ -n $sha ]]; then
            REFS[$p]=${ref#refs/*/} URLS[$p]=$url SHAS[$p]=$sha
            return 0
        fi
    done
    die "$p has no stable/$SERIES, unmaintained/$SERIES or $SERIES-eol"
}

plugin() { echo "enable_plugin $1 ${URLS[$1]} ${REFS[$1]}"; } # plugin <name>: pinned to the resolved ref

# Resolve every ref up front, in this shell: write_local_conf runs inside a
# command substitution, where a failed lookup's die() would only end the
# subshell and a cached ref would never reach refs.txt.
NEEDED=(devstack)
# The projects devstack itself clones. Its stackrc hard-sets TARGET_BRANCH to
# stable/<series> and defaults each <PROJECT>_BRANCH to it, so once a series
# moves to unmaintained/ or -eol the clone fails unless local.conf names the
# resolved ref. Nothing else follows TARGET_BRANCH here: client and oslo
# libraries only come from git when listed in LIBS_FROM_GIT (empty), the deploy
# ramdisk that ironic would build from it is off, and os-test-images and
# tempest are branchless.
CORE_PROJECTS=(requirements keystone glance neutron)
if has_feature core; then CORE_PROJECTS+=(nova placement cinder); fi
if has_swift; then CORE_PROJECTS+=(swift); fi
NEEDED+=("${CORE_PROJECTS[@]}")
if has_feature net; then
    NEEDED+=(neutron neutron-dynamic-routing neutron-fwaas)
    excluded vpnaas || NEEDED+=(neutron-vpnaas)
    excluded bgpvpn || NEEDED+=(networking-bgpvpn)
    excluded taas || NEEDED+=(tap-as-a-service)
fi
if has_feature dns; then NEEDED+=(designate); fi
if has_feature ironic; then NEEDED+=(ironic); fi
if has_feature keymanager; then NEEDED+=(barbican); fi
if has_feature lb; then NEEDED+=(octavia ovn-octavia-provider); fi

# Libraries come from git only when LIBS_FROM_GIT lists them; of those, the
# ones with a refs-file entry get that repository and ref.
LIBS=()
LIB_OVERRIDES=()
if [[ -n $LIBS_FROM_GIT ]]; then
    IFS=, read -ra LIBS <<<"$LIBS_FROM_GIT"
    for lib in "${LIBS[@]}"; do
        [[ -z ${OVR_REF[$lib]:-} ]] || LIB_OVERRIDES+=("$lib")
    done
fi
NEEDED+=(${LIB_OVERRIDES[@]+"${LIB_OVERRIDES[@]}"})

for p in "${NEEDED[@]}"; do resolve "$p"; done
DEVSTACK_REF=${REFS[devstack]}
for p in "${!OVR_REF[@]}"; do
    [[ -n ${REFS[$p]:-} ]] || echo "up.sh: note: refs file entry $p is not used by this run" >&2
done

# clone_at <url> <ref> <dir>: a depth-1 checkout of a branch, a tag, a refs/
# ref or a full commit.
clone_at() {
    if [[ $2 =~ ^[0-9a-f]{40}$ || $2 == refs/* ]]; then
        git init -q "$3" &&
            git -C "$3" remote add origin "$1" &&
            git -C "$3" fetch -q --depth 1 origin "$2" &&
            git -C "$3" checkout -q FETCH_HEAD
    else
        git clone --depth 1 --branch "$2" "$1" "$3"
    fi
}

# lib_var <lib>: the X in stackrc's GITREPO["<lib>"]=${X_REPO:-...}. The names
# are irregular (oslo.config is OSLOCFG, python-novaclient NOVACLIENT), so they
# are read from the devstack being used, not derived.
STACKRC_DIR=$DEVSTACK_DIR
lib_var() {
    sed -n 's/^GITREPO\["'"${1//./\\.}"'"\]=\${\([A-Za-z0-9_]*\)_REPO:-.*/\1/p' "$STACKRC_DIR/stackrc" | head -1
}
LIB_VARS=()
if [[ ${#LIB_OVERRIDES[@]} -gt 0 ]]; then
    if [[ ! -f $DEVSTACK_DIR/stackrc ]]; then
        # A dry run must not leave a devstack checkout behind.
        if $DRY_RUN; then STACKRC_DIR=$SCRATCH/devstack; else STACKRC_DIR=$DEVSTACK_DIR; fi
        clone_at "${URLS[devstack]}" "$DEVSTACK_REF" "$STACKRC_DIR" >/dev/null 2>&1 || die "cannot clone devstack to read its library variable names"
    fi
    for lib in "${LIB_OVERRIDES[@]}"; do
        v=$(lib_var "$lib")
        [[ -n $v ]] || die "library $lib is not one devstack's stackrc installs from git"
        LIB_VARS+=("$v")
    done
fi

# --- public interface ------------------------------------------------------
# --public-interface is a name or a MAC; devstack wants the name.
PUBLIC_IF_RESOLVED=$PUBLIC_INTERFACE
if [[ $PUBLIC_INTERFACE =~ $RE_MAC ]]; then
    PUBLIC_IF_RESOLVED=
    for addr in "$SYSFS_NET"/*/address; do
        [[ -f $addr ]] || continue
        if [[ $(tr 'A-F' 'a-f' <"$addr") == "$(tr 'A-F' 'a-f' <<<"$PUBLIC_INTERFACE")" ]]; then
            PUBLIC_IF_RESOLVED=$(basename "$(dirname "$addr")")
            break
        fi
    done
    if [[ -z $PUBLIC_IF_RESOLVED ]]; then
        if $DRY_RUN; then PUBLIC_IF_RESOLVED=ethX; else die "no interface has the --public-interface MAC"; fi
    fi
fi

# --- local.conf ------------------------------------------------------------

write_local_conf() {
    cat <<EOF
[[local|localrc]]
ADMIN_PASSWORD=$ADMIN_PW
DATABASE_PASSWORD=$DATABASE_PW
RABBIT_PASSWORD=$RABBIT_PW
SERVICE_PASSWORD=$SERVICE_PW
SWIFT_HASH=$SWIFT_HASH_VALUE
DEST=$DEST
LOGFILE=$LOG_DIR/stack.sh.log
GIT_BASE=$GIT_BASE
# The refs devstack's own clones use (see CORE_PROJECTS), not its stable/<series>.
EOF
    local p i
    for p in "${CORE_PROJECTS[@]}"; do
        if [[ -n ${OVR_REF[$p]:-} ]]; then echo "${p^^}_REPO=${URLS[$p]}"; fi
        echo "${p^^}_BRANCH=${REFS[$p]}"
    done
    cat <<EOF
# Full clones, not GIT_DEPTH=1: pbr derives each project's version from its
# tags, so a shallow clone installs as 0.0.0 and pip then rejects any plugin
# that requires a minimum version of it (bagpipe needs networking-bgpvpn>=12)
# or replaces it with a PyPI wheel (neutron-dynamic-routing's neutron>=23).
INSTALL_TEMPEST=False
# One worker per API keeps the all-in-one node inside a runner's 16 GB.
API_WORKERS=1
SERVICE_TIMEOUT=120
disable_service horizon dstat tempest
EOF

    # Opt-in inputs; nothing is written for one that is not set.
    if [[ -n $HOST_IP ]]; then echo "HOST_IP=$HOST_IP"; fi
    if [[ $TLS_PROXY == true ]]; then
        cat <<EOF

# --tls: devstack's TLS proxy. Its CA signs a certificate for this host and
# SERVICE_HOST (HOST_IP); the catalog and every service URL become https.
enable_service tls-proxy
EOF
    fi
    if [[ -n $PUBLIC_RANGE ]]; then echo "FLOATING_RANGE=$PUBLIC_RANGE"; fi
    if [[ -n $PUBLIC_GATEWAY ]]; then echo "PUBLIC_NETWORK_GATEWAY=$PUBLIC_GATEWAY"; fi
    if [[ -n $FLOATING_POOL ]]; then echo "Q_FLOATING_ALLOCATION_POOL=start=${FLOATING_POOL%,*},end=${FLOATING_POOL#*,}"; fi
    if [[ -n $PUBLIC_INTERFACE ]]; then
        cat <<EOF

# A second NIC for the public network (--public-interface): devstack adds it to
# br-ex, the public network is a flat provider network on "public", and the
# bridge mapping is spelled for both backends.
PUBLIC_INTERFACE=$PUBLIC_IF_RESOLVED
Q_USE_PROVIDERNET_FOR_PUBLIC=True
Q_USE_PUBLIC_VETH=False
PUBLIC_PHYSICAL_NETWORK=public
PUBLIC_BRIDGE=br-ex
Q_ASSIGN_GATEWAY_TO_PUBLIC_BRIDGE=False
OVS_BRIDGE_MAPPINGS=public:br-ex
OVN_BRIDGE_MAPPINGS=public:br-ex
EOF
    fi
    if [[ -n $LIBVIRT_TYPE ]]; then
        echo "LIBVIRT_TYPE=$LIBVIRT_TYPE"
    elif [[ ! -e $KVM_DEVICE ]]; then
        echo "# No $KVM_DEVICE: nova would fall back to qemu itself; say so."
        echo "LIBVIRT_TYPE=qemu"
    fi
    if [[ -n $PIP_INDEX ]]; then echo "PYPI_ALTERNATIVE_URL=$PIP_INDEX"; fi
    if [[ -n $LIBS_FROM_GIT ]]; then
        echo "LIBS_FROM_GIT=$LIBS_FROM_GIT"
        for i in "${!LIB_OVERRIDES[@]}"; do
            p=${LIB_OVERRIDES[$i]}
            echo "${LIB_VARS[$i]}_REPO=${URLS[$p]}"
            echo "${LIB_VARS[$i]}_BRANCH=${REFS[$p]}"
        done
    fi

    if [[ $BACKEND == ovs ]]; then
        cat <<EOF

# ML2/OVS (see the header).
Q_AGENT=openvswitch
Q_ML2_PLUGIN_MECHANISM_DRIVERS=openvswitch
Q_ML2_TENANT_NETWORK_TYPE=vxlan
disable_service ovn-controller ovn-northd ovs-vswitchd ovsdb-server q-ovn-metadata-agent q-ovn-agent br-ex-tcpdump br-int-flows
enable_service q-svc q-agt q-dhcp q-l3 q-meta
EOF
    else
        # devstack's defaults already are OVN; spelled out because the vpnaas
        # and fwaas plugin settings pick their drivers from Q_AGENT.
        cat <<EOF

# ML2/OVN (see the header).
Q_AGENT=ovn
Q_ML2_PLUGIN_MECHANISM_DRIVERS=ovn
Q_ML2_TENANT_NETWORK_TYPE=geneve
EOF
    fi

    if has_feature core; then
        echo
        if has_swift; then
            echo "# core: swift with the S3 API, cinder backups into swift."
            echo "enable_service s-account s-container s-object s-proxy s3api c-bak"
        else
            echo "# core without swift: no object store, no S3, and no cinder backup (it backs up to swift)."
            echo "disable_service c-bak"
        fi
        echo "CINDER_ISCSI_HELPER=lioadm"
        echo "VOLUME_BACKING_FILE_SIZE=${VOLUME_SIZE:-10G}"
    else
        echo "disable_service n-api n-cpu n-cond n-sch n-novnc n-api-meta placement-api c-api c-sch c-vol"
    fi

    if has_feature net; then
        cat <<EOF

# net: the neutron extensions koc's network commands cover. Not segment
# ranges: koc has no such commands, and on 2026.2 the plugin can leave no
# default range when neutron's processes start together, so stack.sh's first
# network create fails with "No project network is available".
$(plugin neutron)
enable_service q-qos q-trunk q-metering neutron-segments neutron-port-forwarding neutron-tag-ports-during-bulk-creation neutron-conntrack-helper neutron-ndp-proxy neutron-port-trusted-vif neutron-uplink-status-propagation
$(plugin neutron-dynamic-routing)
EOF
        if ! excluded bgpvpn; then plugin networking-bgpvpn; fi
        if ! excluded vpnaas; then plugin neutron-vpnaas; fi
        plugin neutron-fwaas
        if ! excluded taas; then
            plugin tap-as-a-service
            echo "enable_service taas tap_mirror"
        fi
        # Under OVN, IPsec runs in vpnaas's own agent instead of the L3 agent.
        if [[ $BACKEND == ovn ]] && ! excluded vpnaas; then echo "enable_service q-ovn-vpn-agent"; fi
    fi

    if has_feature dns; then
        cat <<EOF

# dns: designate with its default bind9 backend.
$(plugin designate)
enable_service designate designate-central designate-api designate-worker designate-producer designate-mdns
EOF
        if has_feature net; then echo "enable_service neutron-dns"; fi
    fi

    if has_feature keymanager; then
        cat <<EOF

# keymanager: barbican, simple_crypto (its default), orders processed in the API.
$(plugin barbican)
enable_service barbican-svc barbican-retry barbican-keystone-listener
EOF
    fi

    if has_feature lb; then
        # The provider plugin defaults to amphora, octavia and ovn drivers and
        # the plugin alone would leave amphora the default; this makes OVN the
        # only one. OCTAVIA_NODE=api keeps the worker and the health manager
        # (and their management network) out, and with no amphora there is no
        # image to build.
        cat <<EOF

# lb: octavia with the OVN provider as its only and default provider.
$(plugin octavia)
$(plugin ovn-octavia-provider)
enable_service octavia o-api o-hk o-da
disable_service o-cw o-hm
OCTAVIA_NODE=api
DISABLE_AMP_IMAGE_BUILD=True
OCTAVIA_PROVIDER_DRIVERS="ovn:Octavia OVN driver."
OCTAVIA_PROVIDER_AGENTS=ovn
EOF
    fi

    if has_feature ironic; then
        # IRONIC_IS_HARDWARE with an empty hardware list enrolls nothing and
        # skips virtualbmc and the VMs; BASIC_OPS off skips the deploy ramdisk
        # download. nova keeps libvirt, so ironic is API-only. flat is enabled
        # (noop stays the default) so a test node can hold a real neutron VIF.
        cat <<EOF

# ironic: API + conductor, fake-hardware only (see the header).
$(plugin ironic)
enable_service ir-api ir-cond
IRONIC_IS_HARDWARE=True
IRONIC_HWINFO_FILE=/dev/null
IRONIC_BAREMETAL_BASIC_OPS=False
IRONIC_BUILD_DEPLOY_RAMDISK=False
IRONIC_ENABLED_HARDWARE_TYPES=fake-hardware
IRONIC_DEPLOY_DRIVER=fake-hardware
IRONIC_ENABLED_NETWORK_INTERFACES=noop,flat
IRONIC_DEFAULT_NETWORK_INTERFACE=noop
IRONIC_ENABLED_STORAGE_INTERFACES=noop,fake
# The plugin queues cirros from download.cirros-cloud.net; devstack's own
# default now comes from GitHub, so both would upload an image of the same
# name and --image <name> becomes ambiguous. Keep the plugin's.
DOWNLOAD_DEFAULT_IMAGES=False
EOF
    fi

    # Meta sections end localrc, so they go last.
    if has_swift; then
        # swift's s3token now authenticates to keystone's /v3/s3tokens with a
        # service token (swift ec975b1c7, backported to 2024.1 and 2025.1);
        # devstack only writes these credentials from 2026.2, so on older
        # branches every S3 request is a 401. Mirrors devstack 2026.2's
        # lib/swift; older s3token ignores the extra keys.
        KEYSTONE_SCHEME=http
        if [[ $TLS_PROXY == true ]]; then KEYSTONE_SCHEME=https; fi
        cat <<EOF

[[post-config|/etc/swift/proxy-server.conf]]
[filter:s3token]
auth_type = password
auth_url = $KEYSTONE_SCHEME://\$SERVICE_HOST/identity
project_name = service
project_domain_name = Default
username = swift
user_domain_name = Default
password = $SERVICE_PW
EOF
        # Under --tls keystone is https with devstack's CA.
        if [[ $TLS_PROXY == true ]]; then echo "cafile = \$SSL_BUNDLE_FILE"; fi
    fi
    if has_feature lb; then
        cat <<EOF

[[post-config|/etc/octavia/octavia.conf]]
[api_settings]
default_provider_driver = ovn
EOF
    fi
}

# Real runs clone devstack now: the exact local.conf goes into it.
if ! $DRY_RUN && [[ ! -d "$DEVSTACK_DIR/.git" ]]; then
    clone_at "${URLS[devstack]}" "$DEVSTACK_REF" "$DEVSTACK_DIR"
elif ! $DRY_RUN && [[ -n ${OVR_REF[devstack]:-} ]]; then
    echo "up.sh: note: $DEVSTACK_DIR exists; its checkout is used, not the devstack refs-file entry" >&2
fi

LOCAL_CONF=$(write_local_conf)
printf '%s\n' "$LOCAL_CONF" | redact >"$LOG_DIR/local.conf"
write_refs() {
    for p in "${!REFS[@]}"; do echo "$p ${REFS[$p]} ${SHAS[$p]}"; done | LC_ALL=C sort >"$LOG_DIR/refs.txt"
}
write_refs

echo "== series $SERIES, features $FEATURES${EXCLUDE:+, exclude $EXCLUDE}, backend $BACKEND, devstack $DEVSTACK_REF"
cat "$LOG_DIR/refs.txt"
if $DRY_RUN; then
    cat "$LOG_DIR/local.conf"
    exit 0
fi

# --- GitHub-runner workarounds -------------------------------------------------

# The hosted image ships services devstack wants to install itself. Adapted
# from gophercloud/devstack-action (see the header); harmless on a fresh VM but
# not needed there, so only on --gha.
gha_workarounds() {
    python3 -m pip install --upgrade --only-binary :all: pip
    sudo apt-get update
    sudo apt-get purge -y 'mysql-*' || true
    # A leading "-e " in /etc/hosts (actions/runner-images#12192) and a
    # mismatched erlang both stop rabbitmq from starting.
    sudo sed -i 's/^-e \+//g' /etc/hosts
    sudo apt-get purge -y esl-erlang || true
    sudo apt-get install -y erlang rabbitmq-server
    sudo apt-get install -y runc || true
    sudo apt-get purge -y python3-simplejson python3-pyasn1-modules 'postgresql*' || true
    # ironic's zed and 2024.1 plugins `dpkg -r dnsmasq-base` on jammy to build
    # an older dnsmasq; the runner image's podman CNI dnsname plugin depends
    # on it, so the removal fails and stack.sh with it.
    if has_feature ironic; then
        sudo apt-get purge -y golang-github-containernetworking-plugin-dnsname || true
    fi
}
if [[ "$GHA" == true ]]; then gha_workarounds; fi

# --- pip index ---------------------------------------------------------------

# devstack's PYPI_ALTERNATIVE_URL only reaches pip through a variable it never
# sets, so the index is also written where every pip call (devstack's, its
# venvs' and the plugins') reads it. An existing /etc/pip.conf is left alone.
configure_pip() {
    [[ -n $PIP_INDEX ]] || return 0
    export PIP_INDEX_URL=$PIP_INDEX
    if grep -qs '^[[:space:]]*index-url' /etc/pip.conf; then
        echo "up.sh: warning: /etc/pip.conf already sets an index; --pip-index reaches pip through PIP_INDEX_URL only" >&2
        return 0
    fi
    local host=${PIP_INDEX#*://}
    host=${host#*@}
    host=${host%%[:/]*}
    {
        echo "[global]"
        echo "index-url = $PIP_INDEX"
        if [[ $PIP_INDEX == http://* ]]; then echo "trusted-host = $host"; fi
    } | sudo tee /etc/pip.conf >/dev/null
    sudo chmod 600 /etc/pip.conf
}
configure_pip

# --- stack -------------------------------------------------------------------

# The exact configuration (the copy in the log dir is redacted); it may hold
# passwords and repository credentials.
printf '%s\n' "$LOCAL_CONF" >"$DEVSTACK_DIR/local.conf"
chmod 600 "$DEVSTACK_DIR/local.conf"

# stack.sh fetches cirros from download.cirros-cloud.net with one wget and no
# retry, and that host timing out has failed a whole cell. It skips the fetch
# when the file is already in files/, so on a runner put it there first, from
# cirros's GitHub release mirror (the host runners reach most reliably) with
# the original as a fallback, retrying both. Ironic's plugin adds the uec
# tarball from the same host.
prefetch_cirros() {
    local version file url kind
    version=$(grep -m1 '^CIRROS_VERSION=' "$DEVSTACK_DIR/stackrc" | grep -oE '[0-9]+\.[0-9]+\.[0-9]+')
    [[ -n $version ]] || {
        echo "up.sh: no CIRROS_VERSION in stackrc; leaving the fetch to stack.sh"
        return 0
    }
    mkdir -p "$DEVSTACK_DIR/files"
    for kind in "$@"; do
        file=cirros-$version-$(uname -m)-$kind
        [[ -f $DEVSTACK_DIR/files/$file ]] && continue
        for url in "https://github.com/cirros-dev/cirros/releases/download/$version/$file" \
            "https://download.cirros-cloud.net/$version/$file"; do
            if curl -fsSL --retry 5 --retry-all-errors --connect-timeout 20 -o "$DEVSTACK_DIR/files/$file.part" "$url"; then
                mv "$DEVSTACK_DIR/files/$file.part" "$DEVSTACK_DIR/files/$file"
                echo "up.sh: prefetched $file from $url"
                continue 2
            fi
        done
        rm -f "$DEVSTACK_DIR/files/$file.part"
        echo "up.sh: could not prefetch $file; leaving the fetch to stack.sh"
    done
}
if [[ "$GHA" == true ]]; then
    PREFETCH=()
    if has_feature core || has_feature ironic; then PREFETCH+=(disk.img); fi
    if has_feature ironic; then PREFETCH+=(uec.tar.gz); fi
    if [[ ${#PREFETCH[@]} -gt 0 ]]; then prefetch_cirros "${PREFETCH[@]}"; fi
fi

disk_used_mb() { df -B1M --output=used / | tail -1 | tr -d ' '; }
DISK_BEFORE=$(disk_used_mb)
# Peak RAM: sample every 10s for the length of the stack. `free` is coarse but
# the question is only "does this fit in 16 GB with headroom".
(while sleep 10; do free -m | awk '/^Mem:/ {print $3}'; done) >"$LOG_DIR/mem.samples" &
SAMPLER=$!

START=$(date +%s)
set +e
(cd "$DEVSTACK_DIR" && ./stack.sh)
RC=$?
set -e
# vpnaas's OVN agent can lose its OVSDB lock race at start and exit, and
# stack.sh's final service_check then fails a stack that is otherwise up.
# Restart it, and clear RC only if every other enabled unit is running.
if [[ $RC -ne 0 && $BACKEND == ovn ]] && has_feature net && ! excluded vpnaas && ! sudo systemctl is-active --quiet devstack@q-ovn-vpn-agent.service; then
    echo "up.sh: devstack@q-ovn-vpn-agent is down after stack.sh (rc=$RC); restarting it"
    sudo systemctl restart devstack@q-ovn-vpn-agent.service || true
    sleep 15
    DOWN=$(systemctl list-unit-files 'devstack@*.service' --state=enabled --no-legend | awk '{print $1}' |
        while read -r u; do sudo systemctl is-active --quiet "$u" || echo "$u"; done)
    if [[ -z $DOWN ]]; then
        echo "up.sh: all enabled devstack units are active again; treating stack.sh rc=$RC as ok"
        RC=0
    else
        echo "up.sh: still down: $DOWN"
    fi
fi
STACK_SECONDS=$(($(date +%s) - START))
kill "$SAMPLER" 2>/dev/null || true
SAMPLER=""
MEM_PEAK=$(sort -n "$LOG_DIR/mem.samples" | tail -1)
DISK_DELTA=$(($(disk_used_mb) - DISK_BEFORE))

# refs.txt names what the clones hold, not only what was asked for: stack.sh
# may have kept an existing checkout or reset one.
refresh_refs() {
    local p dir actual
    for p in "${!REFS[@]}"; do
        dir=$DEST/$p
        [[ $p != devstack ]] || dir=$DEVSTACK_DIR
        actual=$(git -C "$dir" rev-parse HEAD 2>/dev/null) || continue
        if [[ $actual != "${SHAS[$p]}" ]]; then
            echo "up.sh: note: $p is at a different commit than its ref resolved to before the run" >&2
            SHAS[$p]=$actual
        fi
    done
    write_refs
}
refresh_refs

# --- fixtures for the tests ----------------------------------------------------

if [[ $RC -eq 0 ]]; then
    set +u
    # shellcheck disable=SC1091
    . "$DEVSTACK_DIR/openrc" admin admin >/dev/null
    set -u
    {
        echo "OS_CLOUD=devstack-admin"
        echo "KOC_FT_SERIES=$SERIES"
        echo "KOC_FT_FEATURES=$FEATURES"
        if [[ -n $EXCLUDE ]]; then echo "KOC_FT_EXCLUDE=$EXCLUDE"; fi
        echo "KOC_FT_BACKEND=$BACKEND"
        if has_feature core; then
            echo "KOC_FT_IMAGE=$(openstack image list -f value -c Name | grep -m1 -i "cirros.*-disk")"
        fi
        if has_swift; then
            # S3 goes to swift's proxy through the s3api middleware, with EC2
            # credentials keystone mints for the admin user.
            {
                read -r ACCESS
                read -r SECRET
            } < <(openstack ec2 credentials create -f value -c access -c secret)
            if [[ $TLS_PROXY == true ]]; then
                echo "AWS_ENDPOINT_URL=https://${SERVICE_HOST:-127.0.0.1}:8080"
                echo "AWS_CA_BUNDLE=$DEST/data/ca-bundle.pem"
            else
                echo "AWS_ENDPOINT_URL=http://${SERVICE_HOST:-127.0.0.1}:8080"
            fi
            echo "AWS_ACCESS_KEY_ID=$ACCESS"
            echo "AWS_SECRET_ACCESS_KEY=$SECRET"
            echo "AWS_REGION=us-east-1"
        fi
    } >"$LOG_DIR/functional.env"
    # The openrc path, resolved: a shell script cannot be read from Go, and
    # these are the variables an operator's `source openrc` leaves behind —
    # bare OS_VOLUME_API_VERSION=3 and ID-only domains included.
    env | grep '^OS_' | sort >"$LOG_DIR/openrc.env"
fi

CA_BUNDLE=""
if [[ $TLS_PROXY == true ]]; then CA_BUNDLE=$DEST/data/ca-bundle.pem; fi
cat >"$LOG_DIR/bringup.json" <<JSON
{
  "series": "$SERIES",
  "features": "$FEATURES",
  "exclude": "$EXCLUDE",
  "backend": "$BACKEND",
  "devstack_ref": "$DEVSTACK_REF",
  "os": "${PRETTY_NAME:-unknown}",
  "kvm": $([[ -e $KVM_DEVICE ]] && echo true || echo false),
  "cpus": $(nproc),
  "mem_total_mb": $(free -m | awk '/^Mem:/ {print $2}'),
  "stack_seconds": $STACK_SECONDS,
  "mem_peak_used_mb": ${MEM_PEAK:-0},
  "disk_delta_mb": $DISK_DELTA,
  "tls": $TLS_PROXY,
  "ca_bundle": "$CA_BUNDLE",
  "stack_rc": $RC
}
JSON
cat "$LOG_DIR/bringup.json"
exit $RC
