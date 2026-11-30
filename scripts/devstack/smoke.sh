#!/usr/bin/env bash
#
# Prove a devstack brought up by scripts/devstack/up.sh actually works, feature
# by feature, before any koc test runs against it. stack.sh exiting 0 is not
# that proof: an agent can be dead, an extension missing, or bind9 unable to
# serve a zone while every API still answers.
#
#   scripts/devstack/smoke.sh [--log-dir DIR] [--koc PATH] [--devstack-dir DIR]
#
# Reads KOC_FT_FEATURES, KOC_FT_EXCLUDE (comma-separated swift, bgpvpn, taas, vpnaas
# left out of the stack) and the S3 credentials from <log-dir>/functional.env.
# Writes <log-dir>/smoke.txt (one PASS/FAIL/WARN line per check, with seconds)
# and <log-dir>/extensions.txt (every neutron extension alias). Exits non-zero
# if any check FAILs; a WARN is an expected per-release absence (tap-mirror
# is not in tap-as-a-service before 2025.1) and is recorded, not failed.

# The probe functions below only ever run as arguments to check/wait_for, which
# the linter cannot follow.
# shellcheck disable=SC2329

set -uo pipefail

LOG_DIR=${LOG_DIR:-$PWD/devstack-logs}
DEVSTACK_DIR=${DEVSTACK_DIR:-$PWD/devstack}
KOC=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        --log-dir)
            LOG_DIR=$2
            shift 2
            ;;
        --devstack-dir)
            DEVSTACK_DIR=$2
            shift 2
            ;;
        --koc)
            KOC=$2
            shift 2
            ;;
        *)
            echo "smoke.sh: unknown argument: $1" >&2
            exit 2
            ;;
    esac
done

set -a
# shellcheck disable=SC1091
. "$LOG_DIR/functional.env"
set +a
set +u
# shellcheck disable=SC1091
. "$DEVSTACK_DIR/openrc" admin admin >/dev/null
set -u
# Every OS_* the openrc exported, for the checks that must run from
# clouds.yaml alone (env --unset each).
mapfile -t OPENRC_VARS < <(compgen -e | grep '^OS_')
KOC_FT_EXCLUDE=${KOC_FT_EXCLUDE:-}
has_feature() { [[ ",$KOC_FT_FEATURES," == *",$1,"* ]]; }
excluded() { [[ ",$KOC_FT_EXCLUDE," == *",$1,"* ]]; }

OUT="$LOG_DIR/smoke.txt"
: >"$OUT"
FAILED=0
# check <name> <command...>: run, time, record PASS/FAIL with the first error
# line (skipping koc's plain-HTTP warnings, which precede the real error).
check() {
    local name=$1 start rc err
    shift
    start=$(date +%s)
    err=$("$@" 2>&1 >/dev/null)
    rc=$?
    if [[ $rc -eq 0 ]]; then
        printf 'PASS %-40s %4ss\n' "$name" $(($(date +%s) - start)) | tee -a "$OUT"
    else
        printf 'FAIL %-40s %4ss  %s\n' "$name" $(($(date +%s) - start)) "$(grep -v -m1 '^WARNING: ' <<<"$err")" | tee -a "$OUT"
        FAILED=1
    fi
}
warn() { printf 'WARN %s\n' "$*" | tee -a "$OUT"; }

# wait_for <seconds> <command...>: poll every 5s until the command succeeds.
wait_for() {
    local deadline=$(($(date +%s) + $1))
    shift
    until "$@"; do
        [[ $(date +%s) -lt $deadline ]] || return 1
        sleep 5
    done
}

catalog_has() { openstack catalog show "$1" -f value -c type >/dev/null; }
agents_alive() { # every neutron agent reports alive (":-)" on older clients)
    ! openstack network agent list -f value -c Alive | grep -qv -e True -e ':-)'
}
extension() { grep -qx "$1" "$LOG_DIR/extensions.txt"; }

# --- always: keystone + neutron ------------------------------------------------

check "catalog: identity" catalog_has identity
check "catalog: network" catalog_has network
check "neutron agents alive" agents_alive
openstack extension list --network -f value -c Alias | sort >"$LOG_DIR/extensions.txt"

# --- core ------------------------------------------------------------------------

server_active() { [[ "$(openstack server show ft-smoke -f value -c status)" == ACTIVE ]]; }
volume_available() { [[ "$(openstack volume show ft-smoke -f value -c status)" == available ]]; }
boot_server() {
    openstack server create --flavor m1.tiny --image "$KOC_FT_IMAGE" --network private ft-smoke >/dev/null &&
        wait_for 600 server_active
}
make_volume() {
    openstack volume create --size 1 ft-smoke >/dev/null && wait_for 300 volume_available
}
volume_services_up() { # scheduler, volume and (with swift) backup
    local want=3
    if excluded swift; then want=2; fi
    [[ $(openstack volume service list -f value -c Binary -c State | grep -c ' up$') -ge $want ]]
}
s3_list() { # ListBuckets via swift's s3api, signed with the EC2 credentials
    # Stdlib SigV4 rather than curl --aws-sigv4: jammy's curl 7.81 omits the
    # x-amz-content-sha256 header s3api requires, and a koc-independent
    # client keeps "the cloud's S3 works" separate from "koc's S3 works".
    python3 - <<'PY'
import datetime, hashlib, hmac, os, sys, urllib.error, urllib.parse, urllib.request
ep, region = os.environ["AWS_ENDPOINT_URL"], os.environ["AWS_REGION"]
ak, sk = os.environ["AWS_ACCESS_KEY_ID"], os.environ["AWS_SECRET_ACCESS_KEY"]
host = urllib.parse.urlparse(ep).netloc
now = datetime.datetime.now(datetime.timezone.utc)
amz, day = now.strftime("%Y%m%dT%H%M%SZ"), now.strftime("%Y%m%d")
payload = hashlib.sha256(b"").hexdigest()
signed = "host;x-amz-content-sha256;x-amz-date"
canon = f"GET\n/\n\nhost:{host}\nx-amz-content-sha256:{payload}\nx-amz-date:{amz}\n\n{signed}\n{payload}"
scope = f"{day}/{region}/s3/aws4_request"
sts = f"AWS4-HMAC-SHA256\n{amz}\n{scope}\n" + hashlib.sha256(canon.encode()).hexdigest()
key = ("AWS4" + sk).encode()
for part in (day, region, "s3", "aws4_request"):
    key = hmac.new(key, part.encode(), hashlib.sha256).digest()
sig = hmac.new(key, sts.encode(), hashlib.sha256).hexdigest()
req = urllib.request.Request(ep + "/", headers={
    "x-amz-date": amz, "x-amz-content-sha256": payload,
    "Authorization": f"AWS4-HMAC-SHA256 Credential={ak}/{scope}, SignedHeaders={signed}, Signature={sig}"})
try:
    urllib.request.urlopen(req, timeout=30)
except urllib.error.HTTPError as e:
    sys.exit(f"HTTP {e.code}: {e.read(300).decode(errors='replace')}")
PY
}
if has_feature core; then
    # block-storage, not volumev3: devstack registers only block-storage from
    # 2025.1 (both before).
    for t in compute image block-storage placement; do check "catalog: $t" catalog_has "$t"; done
    if ! excluded swift; then check "catalog: object-store" catalog_has object-store; fi
    check "cinder services up" volume_services_up
    check "server boots to ACTIVE" boot_server
    openstack server delete --wait ft-smoke >/dev/null 2>&1
    check "volume becomes available" make_volume
    openstack volume delete ft-smoke >/dev/null 2>&1
    if ! excluded swift; then check "s3api ListBuckets" s3_list; fi
fi

# --- net -------------------------------------------------------------------------

if has_feature net; then
    for e in qos trunk segment bgp bgpvpn vpnaas fwaas_v2 taas; do
        if excluded "$e"; then continue; fi
        check "extension: $e" extension "$e"
    done
    if ! excluded taas; then
        if extension tap-mirror; then echo "PASS extension: tap-mirror" | tee -a "$OUT"; else warn "extension: tap-mirror absent (expected before 2025.1)"; fi
    fi
fi

# --- dns -------------------------------------------------------------------------

zone_active() { [[ "$(openstack zone show ft-smoke.example.org. -f value -c status)" == ACTIVE ]]; }
make_zone() {
    openstack zone create --email admin@example.org ft-smoke.example.org. >/dev/null && wait_for 300 zone_active
}
if has_feature dns; then
    check "catalog: dns" catalog_has dns
    check "zone reaches ACTIVE (bind9 via mdns)" make_zone
    openstack zone delete ft-smoke.example.org. >/dev/null 2>&1
fi

# --- keymanager -------------------------------------------------------------------

# Catalog only: python-barbicanclient may not be installed, and koc's own
# secret round trip is the Go suite's.
if has_feature keymanager; then check "catalog: key-manager" catalog_has key-manager; fi

# --- lb --------------------------------------------------------------------------

# Octavia with OVN as its only provider: no amphora, so a load balancer is
# ACTIVE in seconds. It is created with no provider given, so the default is
# what gets proven, and the OVN provider takes only L4 (TCP, SOURCE_IP_PORT,
# TCP monitors).
lb_field() { openstack loadbalancer show ft-smoke -f value -c "$1"; }
lb_active() { [[ "$(lb_field provisioning_status)" == ACTIVE ]]; }
lb_gone() { ! openstack loadbalancer show ft-smoke >/dev/null 2>&1; }
lb_ovn_default() {
    openstack loadbalancer provider list -f value -c name | grep -qx ovn &&
        [[ $(openstack loadbalancer provider list -f value -c name | wc -l) -eq 1 ]]
}
lb_round_trip() {
    openstack loadbalancer create --name ft-smoke --vip-subnet-id private-subnet >/dev/null &&
        wait_for 300 lb_active && [[ "$(lb_field provider)" == ovn ]] &&
        openstack loadbalancer listener create --name ft-smoke --protocol TCP --protocol-port 80 ft-smoke >/dev/null &&
        wait_for 120 lb_active &&
        openstack loadbalancer pool create --name ft-smoke --lb-algorithm SOURCE_IP_PORT --listener ft-smoke --protocol TCP >/dev/null &&
        wait_for 120 lb_active &&
        openstack loadbalancer healthmonitor create --name ft-smoke --delay 5 --timeout 3 --max-retries 3 --type TCP ft-smoke >/dev/null &&
        wait_for 120 lb_active
}
if has_feature lb; then
    check "catalog: load-balancer" catalog_has load-balancer
    check "octavia: ovn is the only provider" lb_ovn_default
    check "load balancer, listener, pool, monitor" lb_round_trip
    openstack loadbalancer delete --cascade --wait ft-smoke >/dev/null 2>&1
    check "load balancer deleted" lb_gone
fi

# --- ironic ----------------------------------------------------------------------

# Ironic's secure-RBAC defaults keep drivers, shards and inspection rules to a
# system-scoped token, so these checks run as devstack's system admin rather
# than the openrc's project admin. A fake-hardware node walking enroll →
# manageable → available proves the conductor works, not just the API; it is
# deleted again so the tests start from an empty node list.
sysadmin() { env "${OPENRC_VARS[@]/#/--unset=}" OS_CLOUD=devstack-system-admin "$@"; }
# The first column is "Supported driver(s)" on older clients and "name" on newer.
fake_driver() { sysadmin openstack baremetal driver list -f value | awk '$1 == "fake-hardware" {f=1} END {exit !f}'; }
node_state() { [[ "$(sysadmin openstack baremetal node show ft-smoke -f value -c provision_state)" == "$1" ]]; }
fake_node_available() {
    sysadmin openstack baremetal node create --driver fake-hardware --name ft-smoke >/dev/null &&
        sysadmin openstack baremetal node manage ft-smoke && wait_for 120 node_state manageable &&
        sysadmin openstack baremetal node provide ft-smoke && wait_for 120 node_state available
}
if has_feature ironic; then
    check "catalog: baremetal" catalog_has baremetal
    check "ironic driver: fake-hardware" fake_driver
    check "fake node reaches available" fake_node_available
    sysadmin openstack baremetal node delete ft-smoke >/dev/null 2>&1
fi

# --- koc ---------------------------------------------------------------------------

if [[ -n "$KOC" ]]; then
    # koc runs from clouds.yaml alone, so drop every OS_* openrc exported: this
    # is the check that the clouds.yaml path works on its own. (It once also
    # hid two koc gaps devstack's openrc exposes — a bare OS_VOLUME_API_VERSION=3
    # and ID-only OS_*_DOMAIN_ID — both since fixed.)
    koc() { env "${OPENRC_VARS[@]/#/--unset=}" OS_CLOUD=devstack-admin "$KOC" "$@" -f json; }
    check "koc catalog list" koc catalog list
    check "koc network list" koc network list
    check "koc network extension list" koc network extension list
    if has_feature core; then
        check "koc server list" koc server list
        check "koc volume list" koc volume list
        check "koc image list" koc image list
        if ! excluded swift; then check "koc s3 bucket list" koc s3 bucket list; fi
    fi
    if has_feature lb; then check "koc loadbalancer list" koc loadbalancer list; fi
    if has_feature dns; then check "koc zone list" koc zone list; fi
    if has_feature keymanager; then check "koc secret list" koc secret list; fi
    if has_feature ironic; then
        kocsys() { sysadmin "$KOC" "$@" -f json; }
        check "koc baremetal driver list" kocsys baremetal driver list
    fi
fi

exit $FAILED
