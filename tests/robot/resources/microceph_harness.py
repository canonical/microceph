"""Robot Framework library: core execution primitives for the MicroCeph harness.

Class-based library exposing the keywords that run commands inside the outer LXD
test VM and the inner LXD containers. Keeping these as Python methods lets the
higher-level harness logic compose them natively (self.run_in_vm(...)) without
BuiltIn().run_keyword() boilerplate.
"""

import glob
import ipaddress
import json
import re
import shlex
import subprocess
import tempfile
import time
import os
import uuid
from collections import namedtuple

from robot.api import logger
from robot.libraries.BuiltIn import BuiltIn
from robot.utils import timestr_to_secs

import placement_status
from cephfs_replication import cephfs_replication_list_has_volume
from rbd_replication import (
    rbd_mirror_health,
    rbd_primary_image_count,
    rbd_synced_image_count,
)
from snap_services import enabled_active_services
from streaming_process import run_streaming_process

# Attribute names are load-bearing: Robot suites read ${result.rc}, ${result.stdout},
# ${result.stderr} via extended-variable syntax, so these must be ATTRIBUTES (namedtuple),
# and the rc field must be named `rc` (NOT `returncode`).
ExecResult = namedtuple("ExecResult", ["rc", "stdout", "stderr"])


# ===========================================================================
# Harness configuration constants
#
# Magic values that were previously hardcoded mid-method, surfaced here so the
# topology, paths, and tool lists are defined once. These are byte-identical to
# the literals they replace -- this block only names/relocates them.
# ===========================================================================

# --- topology ---
NODES = ("node-wrk0", "node-wrk1", "node-wrk2", "node-wrk3")
HEAD_NODE = NODES[0]

# --- microceph paths ---
MICROCEPH_DATA = "/var/snap/microceph"
CEPH_CONF = f"{MICROCEPH_DATA}/current/conf/ceph.conf"
MICROCEPH_CONTROL_SOCKET = f"{MICROCEPH_DATA}/common/state/control.socket"
SNAP_META_PATH = "/snap/microceph/current/meta/snap.yaml"
SNAP_REVISION_DIR = "/snap/microceph/x1"
SNAP_MOUNT_UNIT = "snap-microceph-x1.mount"
SNAP_APPARMOR_PROFILE = "/var/lib/snapd/apparmor/profiles/snap.microceph.daemon"

# --- snap interfaces / tools ---
SNAP_INTERFACES = ("block-devices", "hardware-observe", "mount-observe", "load-rbd",
                   "microceph-support", "network-bind", "process-control")
SNAP_INTERFACES_MINIMAL = ("block-devices", "hardware-observe", "mount-observe")
VM_APT_TOOLS = ("s3cmd", "jq")

# --- images / builder ---
IMG_BUILDER_NAME = "microceph-img-builder"
BASE_IMAGE_ALIAS = "ubuntu-22.04"
MICROCEPH_IMAGE_ALIAS = "ubuntu-22.04-microceph"
# raw.lxc device-allow block; the \n is a LITERAL backslash-n for the remote printf.
RAW_LXC_DEVICE_ALLOW = "lxc.cgroup2.devices.allow = b 7:* rwm\\nlxc.cgroup2.devices.allow = c 10:237 rwm"

# --- in-instance preflight probe (#836) ---
# (name, url, headers): the endpoints probe_endpoints checks in tests/scripts/preflight.sh,
# probed from the instance that is about to install rather than from the runner.
PREFLIGHT_ENDPOINTS = (
    ("snap-store", "https://api.snapcraft.io/v2/snaps/info/lxd", ("Snap-Device-Series: 16",)),
    ("ubuntu-archive", "https://archive.ubuntu.com/ubuntu/dists/noble/InRelease", ()),
)
# The probe uses curl, the same tool as tests/scripts/preflight.sh; the Ubuntu images the
# harness launches ship it by default. A missing curl is reported as a harness error,
# never as a network outage.
PREFLIGHT_ATTEMPTS = 3
PREFLIGHT_BACKOFF = 2
PREFLIGHT_CONNECT_TIMEOUT = 5
PREFLIGHT_MAX_TIME = 10

# --- bounded retry for transient Snap Store errors (#838) ---
# Only the store error texts seen in CI are retried (plus 5xx in place of 408, as
# #838 asks); every other snap failure stays fatal on the first attempt.
SNAP_STORE_TRANSIENT_RE = re.compile(
    r"cannot get nonce from store: store server returned status (?:408|5\d\d)"
    r"|cannot fetch assertion: got unexpected HTTP status code (?:408|5\d\d)"
    r"|cannot get nonce from store: .*Client\.Timeout exceeded while awaiting headers"
)
SNAP_RETRY_ATTEMPTS = 3
SNAP_RETRY_BACKOFF = 5

# --- apt-get flags and bounded retry for archive stalls (#842) ---
# apt's own retries cover fetches it sees fail (timeout, reset); it does not retry a
# 404, and it cannot help while data merely trickles, which is what the harness-level
# retry below is for. Only _apt_cmd spells the flags: callers go through apt_update /
# apt_install and never build an apt-get string themselves.
APT_RETRY_FLAGS = "-o Acquire::Retries=3 -o Acquire::http::Timeout=30"
APT_RETRY_ATTEMPTS = 2
APT_RETRY_BACKOFF = 10
# A harness timeout only kills the local lxc client: the apt-get it started keeps
# running inside the instance and keeps the apt lock, so a second attempt would fail
# on the lock. Each attempt is therefore bounded INSIDE the instance by coreutils
# `timeout` (rc 124 as well); the harness timeout, this much longer, is the backstop.
APT_KILL_AFTER = 10
APT_HARNESS_MARGIN = 15

# --- snap artefact ---
SNAP_DEST_NAME = "microceph_0_amd64.snap"
LOCAL_SNAP_GLOB = "~/microceph_*.snap"
MNT_SNAP_GLOB = "/mnt/microceph_*.snap"

# --- loop devices ---
LOOP_DEV_PREFIX = "/dev/sdi"
DEFAULT_LOOP_SUFFIXES = ("a", "b", "c")

# --- hurl fixtures ---
# Hurl fixtures copied into ~/tests/hurl on the outer VM by copy_hurl_files_to_vm.
HURL_FILES = (
    "disks-delete.hurl",
    "disks-encryption-support-supported.hurl",
    "disks-encryption-support-unsupported.hurl",
    "disks-list.hurl",
    "disks-post-dryrun.hurl",
    "maintenance-put-failed.hurl",
    "services-mon.hurl",
)

# --- file-copy manifests: (src_rel_to_repo, dest_on_vm, chmod_x) ---
HARNESS_SCRIPTS = (
    ("tests/scripts/actionutils.sh", "/root/actionutils.sh", True),
    ("tests/scripts/adoptutils.sh",  "/root/adoptutils.sh",  True),
)
DSL_SCRIPTS = (
    ("tests/scripts/test_dsl_functest.sh", "/root/test_dsl_functest.sh", True),
)


# The class name intentionally matches the module name (microceph_harness) so that
# Robot Framework's "Library microceph_harness.py" path import auto-selects this class
# as the library. A differently-named class (e.g. MicroCephHarness) would require the
# resources/ dir on PYTHONPATH for the dotted "module.ClassName" import form, which the
# path-based import does not provide.
class microceph_harness:
    """Core execution primitives for the MicroCeph Robot Framework harness.

    Runs commands inside the outer LXD test VM and the inner LXD containers,
    mirroring the keyword bodies previously defined in microceph_harness.resource.
    """

    ROBOT_LIBRARY_SCOPE = "SUITE"

    # -----------------------------------------------------------------------
    # Private helpers
    # -----------------------------------------------------------------------

    def _outer_vm(self):
        """Returns the current outer VM name from the Robot ${OUTER_VM} variable.

        Read lazily on every call rather than cached in __init__: calling BuiltIn()
        during library import raises RobotNotRunningError (the class is instantiated
        for keyword discovery before a run context exists). The launcher updates
        ${OUTER_VM} before starting the VM so teardown observes the chosen name
        even when setup fails.
        """
        return BuiltIn().get_variable_value("${OUTER_VM}", "microceph-test-vm")

    def _vm_argv(self, *rest, vm=None):
        """Builds the argv that runs *rest* inside the outer VM via lxc exec.

        Pass vm= to target a different LXD VM: the multi-VM RGW placement
        suite runs sibling guest VMs (real independent members) rather than
        containers inside one outer VM.
        """
        return ["lxc", "exec", "-n", vm or self._outer_vm(), "--", *rest]

    def _ct_argv(self, container, *rest):
        """Builds the argv that runs *rest* inside *container* via the outer VM."""
        return ["lxc", "exec", "-n", self._outer_vm(), "--", "lxc", "exec", "-n", container, "--", *rest]

    def _exec(self, argv, timeout):
        """Runs *argv* with shell=False and returns an ExecResult. No logging.

        On timeout the child (and, since it is not a new session, only the child)
        is terminated and a non-zero ExecResult is returned rather than raising.
        This mirrors Robot Framework's ``Run Process`` default ``on_timeout=terminate``
        behaviour that the original keywords relied on -- a timed-out command yields
        a result with a non-zero rc, so callers polling via Run In VM keep looping
        instead of crashing.
        """
        try:
            cp = subprocess.run(argv, capture_output=True, text=True, timeout=int(timeout))
            return ExecResult(cp.returncode, cp.stdout, cp.stderr)
        except subprocess.TimeoutExpired as exc:
            out = exc.stdout.decode() if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            err = exc.stderr.decode() if isinstance(exc.stderr, bytes) else (exc.stderr or "")
            return ExecResult(124, out, f"{err}\nCommand timed out after {timeout}s")

    @staticmethod
    def _coerce_xtrace(value):
        """Returns True when *value* represents a truthy XTRACE setting.

        Pure helper so the truthiness rule can be unit-tested without a running
        Robot context. Handles both the Robot bool default ${False} and a CLI
        string like 'True'.
        """
        return str(value).upper() in ("TRUE", "YES", "1")

    def _xtrace(self):
        """Returns True when ${XTRACE} is truthy.

        Handles both the Robot bool default ${False} and a CLI string 'True'.
        """
        return self._coerce_xtrace(BuiltIn().get_variable_value("${XTRACE}", False))

    def _suite_failed(self):
        """Returns True when the current suite has already failed (read during teardown).

        Robot exposes ${SUITE STATUS} as PASS/FAIL during suite teardown. Teardown
        diagnostics stream to the console only on failure, so a green run does not flood
        the console with a 200-line snap-logs dump.
        """
        status = BuiltIn().get_variable_value("${SUITE STATUS}", "")
        return str(status).upper() == "FAIL"

    # -----------------------------------------------------------------------
    # Host dependency checking
    # -----------------------------------------------------------------------

    def require_host_commands(self, *commands):
        """Fails immediately if any listed command is absent from the host PATH.

        Call this in Suite Setup for tests that run directly on the host runner.
        For VM-based tests, lxc is checked automatically inside Launch Outer Test VM.
        """
        for cmd in commands:
            # `command -v` is a shell builtin, so a shell is required; pass cmd as a positional
            # ($1) rather than interpolating it into the script string (no quoting/injection risk).
            res = subprocess.run(["bash", "-c", 'command -v "$1" >/dev/null 2>&1', "--", cmd])
            if res.returncode != 0:
                raise AssertionError(
                    f"Missing host dependency: '{cmd}' not found in PATH. "
                    "Install it before running this suite."
                )

    # -----------------------------------------------------------------------
    # Command tracing
    #
    # Every command run inside the VM or a container is echoed to the CI console
    # as "+ <command>" followed by its stdout -- the set -x tracing the pre-Robot
    # bash CI produced, restored at the one layer all exec helpers funnel through
    # so no call site can be silent. Poll-loop probes and value getters pass
    # quiet=True to keep the console readable; their output still lands in log.html.
    #
    # The command is echoed BEFORE it runs (_echo_cmd) and its output after
    # (_log_exec), as set -x does. A command that hangs therefore names itself on
    # the console while it hangs; echoing only after the call returns would leave
    # the console silent until the timeout expires -- or forever, if the CI job's
    # own timeout kills the run first.
    # -----------------------------------------------------------------------

    def _echo_cmd(self, label, quiet):
        """Echoes "+ <label>" to the console before *label* is executed.

        *label* is the logical command (e.g. "microceph disk add ..." or
        "[node-wrk0] microceph status"), not the raw nested lxc argv.
        """
        if not quiet:
            logger.console(f"+ {label}")

    def _log_exec(self, label, res, quiet):
        """Logs the result of *label* once it has run.

        The full result always goes to log.html via logger.info; the console gets the
        command's stdout unless *quiet* is set (poll-loop probes, bulk getters). The
        "+ <label>" line itself was already printed by _echo_cmd before the command ran.
        """
        logger.info(f"+ {label} rc={res.rc}: {res.stdout}")
        logger.info(f"STDERR: {res.stderr}")
        if not quiet:
            body = res.stdout.rstrip()
            if body:
                logger.console(body)

    # -----------------------------------------------------------------------
    # Core execution helpers
    # -----------------------------------------------------------------------

    def run_in_vm(self, bash_cmd, timeout=300, quiet=False, vm_name=None):
        """Runs an arbitrary bash command inside the outer VM (no fail on non-zero).

        bash -eo pipefail: pipe failures and early command failures propagate to the exit code,
        mirroring the set -e behaviour of the original bash CI steps.
        lxc exec -n (--disable-stdin) wires the command's stdin to /dev/null. Without it the
        command inherits Robot's stdin (a tty on interactive runs, Robot Framework >= 7.0), and
        commands that read stdin to EOF when it is not a tty -- notably lxc init / lxc launch,
        which slurp instance config YAML from stdin -- block forever on a tty that never EOFs.

        Pass vm_name= to run inside a different LXD VM (guest-VM suites); the
        default remains ${OUTER_VM} so existing callers are unchanged.
        """
        self._echo_cmd(bash_cmd, quiet)
        res = self._exec(self._vm_argv("bash", "-eo", "pipefail", "-c", bash_cmd, vm=vm_name), timeout)
        self._log_exec(bash_cmd, res, quiet)
        return res

    def run_in_vm_and_check(self, bash_cmd, timeout=300, quiet=False, vm_name=None):
        """Runs a bash command inside the outer VM and fails on non-zero rc."""
        res = self.run_in_vm(bash_cmd, timeout, quiet, vm_name=vm_name)
        if res.rc != 0:
            raise AssertionError(
                f"Command failed (rc={res.rc}):\nSTDERR: {res.stderr}\nSTDOUT: {res.stdout}"
            )
        return res

    def run_in_vm_must_fail(self, bash_cmd, timeout=120, quiet=False, vm_name=None):
        """Runs a bash command inside the outer VM and fails if it SUCCEEDS (expects non-zero)."""
        res = self.run_in_vm(bash_cmd, timeout, quiet, vm_name=vm_name)
        if res.rc == 0:
            raise AssertionError(f"Expected failure but command succeeded: {bash_cmd}")
        return res

    def run_in_container(self, container, cmd, timeout=300, quiet=False):
        """Runs cmd inside an inner LXD container via the outer VM.

        ${cmd} is written to a temp file by the local runner using Python file I/O
        and pushed into the container with lxc file push, so it is never interpreted
        by any intermediate shell regardless of what characters it contains.
        bash -eo pipefail: mirrors set -e semantics so any failing command or pipe stage
        inside the container fails the keyword immediately.
        """
        # Echoed before the pushes, not just before the exec, so a hang in either
        # lxc file push is attributed to the command it was staging.
        self._echo_cmd(f"[{container}] {cmd}", quiet)
        name = f"rf_cmd_{uuid.uuid4().hex[:8]}.sh"
        remote = f"/tmp/{name}"
        with tempfile.NamedTemporaryFile("w", suffix=".sh", delete=False) as f:
            f.write(cmd)
            local = f.name
        try:
            self._push_with_forkfile_retry(
                ["lxc", "file", "push", local, f"{self._outer_vm()}{remote}"],
                "push script to outer VM",
            )
            self._push_with_forkfile_retry(
                self._vm_argv("lxc", "file", "push", remote, f"{container}{remote}"),
                f"push script to {container}",
            )
            res = self._exec(self._ct_argv(container, "bash", "-eo", "pipefail", remote), timeout)
            self._log_exec(f"[{container}] {cmd}", res, quiet)
        finally:
            try:
                self._exec(self._ct_argv(container, "rm", "-f", remote), 10)
            except Exception:
                pass
            try:
                self._exec(self._vm_argv("rm", "-f", remote), 10)
            except Exception:
                pass
            try:
                os.unlink(local)
            except OSError:
                pass
        if res.rc != 0:
            raise AssertionError(
                f"Command failed (rc={res.rc}):\nSTDERR: {res.stderr}\nSTDOUT: {res.stdout}"
            )
        return res

    @staticmethod
    def _is_forkfile_socket_error(stderr):
        """Returns True when an lxc file push failure is the transient forkfile socket error.

        Observed as 'forkfile.sock: read: connection reset by peer' and
        'dial unix ... forkfile.sock: connect: no such file or directory'.
        Pure helper so the match is unit-testable.
        """
        return "forkfile.sock" in (stderr or "")

    @staticmethod
    def _infra_annotation_line(kind, message):
        """Builds the Infra workflow-annotation line for *kind* (see preflight.sh).

        Pure helper so the annotation format stays unit-testable; the shell
        twin is preflight_fail() in tests/scripts/preflight.sh.
        """
        return f"::error title=Infra::kind={kind} {message}"

    def _infra_annotate(self, kind, message):
        """Emits the *kind* Infra annotation to the console and the step summary.

        Lets the ci-health dashboard bucket the failure as infrastructure
        rather than suite flakiness (convention from #836).
        """
        summary_line = f"kind={kind} {message}"
        logger.console(self._infra_annotation_line(kind, message))
        summary = os.environ.get("GITHUB_STEP_SUMMARY")
        if summary:
            try:
                with open(summary, "a") as f:
                    f.write(summary_line + "\n")
            except OSError as exc:
                logger.info(f"could not append to step summary (ignored): {exc}")

    def _push_with_forkfile_retry(self, argv, errlabel):
        """Runs one lxc file push, retrying up to 3 attempts on forkfile socket errors.

        The nested-LXD forkfile helper socket can reset or vanish momentarily;
        only that error is retried -- every other failure stays fatal. On
        exhaustion the retry emits the kind=lxd-socket Infra annotation so
        the failure is classified as infrastructure.
        """
        res = None
        for attempt in range(3):
            res = self._exec(argv, 30)
            if res.rc == 0:
                return res
            if not self._is_forkfile_socket_error(res.stderr):
                break
            if attempt < 2:
                logger.console(
                    f"[setup] forkfile socket error on push ({errlabel}), attempt {attempt + 1}/3, retrying in 5s..."
                )
                time.sleep(5)
        if self._is_forkfile_socket_error(res.stderr):
            self._infra_annotate("lxd-socket", f"Failed to {errlabel} after 3 attempts: {res.stderr.strip()}")
        raise AssertionError(f"Failed to {errlabel}: {res.stderr}")

    @staticmethod
    def _last_line(text):
        """Returns the last non-blank line of *text* (stripped), or "" when there is none.

        Pure helper: Infra annotations must stay on one line, and the last stderr line
        is the one that names the error (curl, snapd and apt all end on it).
        """
        lines = [line.strip() for line in (text or "").splitlines() if line.strip()]
        return lines[-1] if lines else ""

    @staticmethod
    def _preflight_argv(url, headers=()):
        """Builds the single-attempt curl probe argv for *url* (pure helper).

        curl -f exits 0 only on an HTTP status below 400. Retries are done by the
        caller, so curl gets no --retry here.
        """
        argv = [
            "curl", "-sSf", "-o", "/dev/null",
            "--connect-timeout", str(PREFLIGHT_CONNECT_TIMEOUT),
            "--max-time", str(PREFLIGHT_MAX_TIME),
        ]
        for header in headers:
            argv += ["-H", header]
        return argv + [url]

    @staticmethod
    def _preflight_endpoint(spec):
        """Parses an extra endpoint given as 'name=url' (the preflight.sh form) into (name, url, ())."""
        name, sep, url = str(spec).partition("=")
        if not sep or not name or not url:
            raise ValueError(f"extra preflight endpoint must be name=url, got: {spec!r}")
        return (name, url, ())

    @staticmethod
    def _preflight_message(where, failed):
        """Builds the PREFLIGHT failure message naming *where* and every failed (name, url, headers)."""
        names = ", ".join(f"{name} ({url})" for name, url, _ in failed)
        return f"PREFLIGHT: endpoint checks failed from {where}: {names}"

    def _preflight_exec(self, container, argv, timeout, vm_name=None):
        """Runs probe *argv* in *container*, or in the VM (default outer VM) when empty. Never raises."""
        if container:
            return self.exec_in_container(container, *argv, timeout=timeout, quiet=True)
        return self.run_in_vm(shlex.join(argv), timeout, quiet=True, vm_name=vm_name)

    def probe_instance_network(self, container="", *extra_endpoints, vm_name=None):
        """Fails fast with a kind=preflight Infra annotation when the Snap Store or archive is unreachable.

        Runs where the install is about to run: inside *container*, or in the outer VM
        when *container* is empty. Extra endpoints are given as 'name=url'. Each endpoint
        gets up to PREFLIGHT_ATTEMPTS single-shot curl probes; one that answered is not
        probed again. A missing curl is a harness error, not a preflight failure: it is
        raised without an Infra annotation. The runner-side twin is probe_endpoints in
        tests/scripts/preflight.sh, which cannot see the network path of a nested
        instance (#836). *vm_name* probes that VM instead of the outer VM.
        """
        vm = self._outer_vm()
        if container:
            where = f"container {container} in outer VM {vm}"
        else:
            where = f"VM {vm_name}" if vm_name else f"outer VM {vm}"
        pending = list(PREFLIGHT_ENDPOINTS) + [self._preflight_endpoint(spec) for spec in extra_endpoints]
        attempt = [0]

        def all_reachable():
            attempt[0] += 1
            failed = []
            for name, url, headers in pending:
                res = self._preflight_exec(
                    container, self._preflight_argv(url, headers), PREFLIGHT_MAX_TIME + 10, vm_name=vm_name
                )
                if res.rc == 127:
                    # Command not found: both lxc exec and the VM shell return 127 when the
                    # binary is missing. A packaging problem must never be labelled kind=preflight.
                    raise AssertionError(f"[preflight] curl not found in {where}; the reachability probe needs curl")
                if res.rc != 0:
                    logger.console(
                        f"[preflight] {name} unreachable from {where} "
                        f"(attempt {attempt[0]}/{PREFLIGHT_ATTEMPTS}): {self._last_line(res.stderr)}"
                    )
                    failed.append((name, url, headers))
            pending[:] = failed
            if failed and attempt[0] >= PREFLIGHT_ATTEMPTS:
                # Raised from inside the predicate so the last attempt is not followed
                # by one more backoff sleep before the failure is reported.
                message = self._preflight_message(where, failed)
                self._infra_annotate("preflight", message)
                raise AssertionError(message)
            return not failed

        self._poll_until(all_reachable, PREFLIGHT_ATTEMPTS, PREFLIGHT_BACKOFF, fail_msg="")

    @staticmethod
    def _is_transient_snap_store_error(stderr):
        """Returns True when a snap failure is one of the transient Snap Store errors (pure helper).

        Observed as 'cannot get nonce from store: store server returned status 408',
        'cannot fetch assertion: got unexpected HTTP status code 408 via GET to ...' and
        'cannot get nonce from store: Post ...: net/http: request canceled while waiting
        for connection (Client.Timeout exceeded while awaiting headers)'.
        """
        return bool(SNAP_STORE_TRANSIENT_RE.search(stderr or ""))

    def _retry_transient(self, run_fn, is_transient_fn, attempts, backoff, kind, errlabel):
        """Calls run_fn() until rc 0, retrying only results that is_transient_fn accepts.

        run_fn is a zero-arg callable returning an ExecResult from a NON-raising exec
        helper. A failure that is_transient_fn rejects raises at once with the usual
        'Command failed' text. When all *attempts* fail transiently the *kind* Infra
        annotation is emitted and the same error is raised: exhaustion fails the
        suite, it never skips it.
        """
        state = {"attempt": 0, "res": None}

        def succeeded():
            state["attempt"] += 1
            res = run_fn()
            state["res"] = res
            if res.rc == 0:
                return True
            failure = f"Command failed (rc={res.rc}):\nSTDERR: {res.stderr}\nSTDOUT: {res.stdout}"
            if not is_transient_fn(res):
                raise AssertionError(failure)
            if state["attempt"] >= attempts:
                # Raised from inside the predicate so the last attempt is not followed
                # by one more backoff sleep before the failure is reported.
                self._infra_annotate(kind, f"{errlabel} failed after {attempts} attempts: {detail(res)}")
                raise AssertionError(failure)
            return False

        def detail(res):
            return self._last_line(res.stderr) or f"rc={res.rc} with no error output"

        def announce():
            logger.console(
                f"[setup] transient {kind} error ({errlabel}), attempt {state['attempt']}/{attempts}: "
                f"{detail(state['res'])}; retrying in {backoff}s..."
            )

        self._poll_until(succeeded, attempts, backoff, fail_msg="", between=announce)
        return state["res"]

    def run_in_vm_with_snap_retry(self, bash_cmd, timeout=300, vm_name=None):
        """Runs a snap command inside the outer VM (or vm_name), retrying transient Snap Store errors.

        Same result and failure text as Run In VM And Check; exhaustion emits kind=snap-store.
        """
        where = f"VM {vm_name}" if vm_name else f"outer VM {self._outer_vm()}"
        return self._retry_transient(
            lambda: self.run_in_vm(bash_cmd, timeout, vm_name=vm_name),
            lambda res: self._is_transient_snap_store_error(res.stderr),
            SNAP_RETRY_ATTEMPTS, SNAP_RETRY_BACKOFF, "snap-store", f"'{bash_cmd}' in {where}",
        )

    def run_in_container_with_snap_retry(self, container, cmd, timeout=300, shell="sh"):
        """Runs a snap command inside *container*, retrying transient Snap Store errors.

        Same result and failure text as Run In Container And Check; exhaustion emits kind=snap-store.
        """
        return self._retry_transient(
            lambda: self.run_in_container_unchecked(container, cmd, timeout, shell),
            lambda res: self._is_transient_snap_store_error(res.stderr),
            SNAP_RETRY_ATTEMPTS, SNAP_RETRY_BACKOFF, "snap-store", f"'{cmd}' in container {container}",
        )

    @staticmethod
    def _apt_bounded_cmd(cmd, timeout):
        """Wraps *cmd* so it is killed inside the instance after *timeout* seconds (pure helper).

        coreutils timeout signals the whole process group, so an apt-get behind sudo
        or behind '&&' dies too and releases the apt lock before the next attempt.
        """
        return f"timeout --kill-after={APT_KILL_AFTER} {int(timeout)} sh -c {shlex.quote(cmd)}"

    @staticmethod
    def _is_transient_apt_stall(res):
        """Returns True when an apt-get attempt timed out before printing anything (pure helper).

        The archive stalls seen in CI are rc 124 with empty stdout: apt-get -qq is
        silent while it downloads. Any output means dpkg had started unpacking, and
        any other rc is a real apt error; neither is retried.
        """
        return res.rc == 124 and not (res.stdout or "").strip()

    @staticmethod
    def _apt_label_timeout(res, timeout):
        """Gives an in-instance timeout (rc 124, silent) the stderr text of a harness timeout (pure helper).

        coreutils timeout prints nothing, so without this the failure would read
        'Command failed (rc=124)' with empty STDERR instead of 'Command timed out after Ns'.
        """
        if res.rc == 124 and not (res.stderr or "").strip():
            return res._replace(stderr=f"Command timed out after {timeout}s (killed inside the instance)")
        return res

    @staticmethod
    def _apt_cmd(args, packages=()):
        """Builds 'sudo apt-get <APT_RETRY_FLAGS> <args> [<packages>]' (pure helper).

        The one place the retry flags are spelled. *packages* is an iterable of package
        names, or a whitespace-separated string (the form a Robot call passes).
        """
        if isinstance(packages, str):
            packages = packages.split()
        words = ["sudo", "apt-get", APT_RETRY_FLAGS, args, *map(str, packages)]
        return " ".join(words)

    def _run_apt(self, container, cmd, timeout, label, vm_name=None):
        """Runs one apt-get *cmd* in *container* (VM when empty, default outer VM) with one retry when it stalls.

        *timeout* bounds each attempt inside the instance; *label* names the command in
        the kind=apt Infra annotation on exhaustion. Only apt_update / apt_install call
        this, so *cmd* always comes from _apt_cmd.
        """
        bounded = self._apt_bounded_cmd(cmd, timeout)
        harness_timeout = int(timeout) + APT_HARNESS_MARGIN
        if container:
            where = f"container {container}"

            def run():
                return self.run_in_container_unchecked(container, bounded, harness_timeout)
        else:
            where = f"VM {vm_name}" if vm_name else f"outer VM {self._outer_vm()}"

            def run():
                return self.run_in_vm(bounded, harness_timeout, vm_name=vm_name)

        return self._retry_transient(
            lambda: self._apt_label_timeout(run(), timeout),
            self._is_transient_apt_stall,
            APT_RETRY_ATTEMPTS, APT_RETRY_BACKOFF, "apt", f"'{label}' in {where}",
        )

    def apt_update(self, container="", timeout=120, vm_name=None):
        """Runs 'apt-get update' in *container*, or in the VM (default outer VM) when *container* is empty.

        The Acquire retry flags and the one retry on a silent stall are applied here;
        callers pass nothing but the target. *timeout* bounds each attempt.
        """
        return self._run_apt(container, self._apt_cmd("update -qq"), timeout, "apt-get update", vm_name=vm_name)

    def apt_install(self, packages, container="", timeout=300, vm_name=None):
        """Installs *packages* (an iterable of names) in *container*, or in the VM (default outer VM) when empty.

        Same flags and stall retry as apt_update; run apt_update first. *timeout*
        bounds each attempt.
        """
        if isinstance(packages, str):
            packages = packages.split()
        packages = [str(pkg) for pkg in packages]
        if not packages:
            raise ValueError("apt_install needs at least one package name")
        return self._run_apt(
            container, self._apt_cmd("-qq -y install", packages), timeout, f"apt-get install {' '.join(packages)}",
            vm_name=vm_name,
        )

    def exec_in_container(self, container, *argv, timeout=300, check=False, quiet=False):
        """Runs a single command (no inner shell) inside *container* via the outer VM.

        Direct argv through _ct_argv (one round-trip, shell=False). Non-raising by
        default; pass check=True to fail on non-zero rc. Use this instead of
        hand-building 'lxc exec <node> -- <cmd>' strings.
        """
        label = f"[{container}] {' '.join(str(a) for a in argv)}"
        self._echo_cmd(label, quiet)
        res = self._exec(self._ct_argv(container, *argv), timeout)
        self._log_exec(label, res, quiet)
        if check and res.rc != 0:
            raise AssertionError(f"Command failed (rc={res.rc}):\nSTDERR: {res.stderr}\nSTDOUT: {res.stdout}")
        return res

    def run_in_container_unchecked(self, container, cmd, timeout=300, shell="sh", quiet=False):
        """Runs *cmd* under <shell> -c inside *container*; returns the result WITHOUT raising.

        For inner pipelines whose non-zero rc is a VALID outcome -- grep -c, '... || echo 0',
        '... && echo yes || echo no', getters. Default shell is plain 'sh' (NOT bash -eo pipefail):
        errexit/pipefail would abort a 'grep -c' that finds nothing before the trailing '|| echo ...'
        and change the captured stdout. One round-trip (no temp-file push), so it is safe in poll loops.
        """
        self._echo_cmd(f"[{container}] {cmd}", quiet)
        res = self._exec(self._ct_argv(container, shell, "-c", cmd), timeout)
        self._log_exec(f"[{container}] {cmd}", res, quiet)
        return res

    def run_in_container_and_check(self, container, cmd, timeout=300, shell="sh", quiet=False):
        """Runs *cmd* under <shell> -c inside *container* and fails on non-zero rc.

        A lightweight alternative to run_in_container (no temp-file push) for simple
        'sh -c "A && B && C"' commands that must succeed.
        """
        res = self.run_in_container_unchecked(container, cmd, timeout, shell, quiet)
        if res.rc != 0:
            raise AssertionError(f"Command failed (rc={res.rc}):\nSTDERR: {res.stderr}\nSTDOUT: {res.stdout}")
        return res

    def remove_cluster_member_with_retry(
        self, container, node, force=False, attempts=3, interval="10s", timeout=120
    ):
        """Removes a cluster member, tolerating an ambiguous completed retry.

        A timed-out remove may complete on the server, causing the next attempt
        to report that the member was not found. Treat that sequence as success,
        but reject an initial not-found response so a bad member name is not
        silently accepted.
        """
        command = f"microceph cluster remove {node}"
        if force:
            command += " --force"

        last_result = [None]
        saw_other_failure = [False]

        def predicate():
            last_result[0] = self.run_in_container_unchecked(container, command, timeout, quiet=False)
            if last_result[0].rc == 0:
                return True

            not_found = self._is_member_not_found_error(last_result[0].stderr)
            if not_found and saw_other_failure[0]:
                return True
            if not not_found:
                saw_other_failure[0] = True
            return False

        self._poll_until(
            predicate,
            attempts=attempts,
            interval=interval,
            fail_msg=lambda: (
                f"Command failed after {attempts} attempts (rc={last_result[0].rc}):\n"
                f"STDERR: {last_result[0].stderr}\nSTDOUT: {last_result[0].stdout}"
            ),
        )
        return last_result[0]

    def run_in_head_node(self, cmd, timeout=300, quiet=False):
        """Runs cmd inside node-wrk0 container."""
        return self.run_in_container(HEAD_NODE, cmd, timeout, quiet)

    def run_script_in_vm_with_trace(self, script, args="", timeout=3600):
        """Runs a script inside the outer VM, honouring ${XTRACE}.

        Output streams in real time via streaming_process.py. When ${XTRACE}
        is truthy the script runs under bash -x, tracing the whole script
        body. The -x must sit on the bash that executes the script file --
        a wrapping "bash -x -c '...'" would only trace the single dispatch
        line because the script then runs as an untraced child process.
        No bash -c wrapper is used, so ${script} must be an absolute path
        (lxc exec spawns no shell, hence no tilde expansion).

        The command is built as an argv list and run with shell=False (see
        run_streaming_process's list form) so script/args/VM-name components are
        never reinterpreted by a host shell. The -x, when tracing, sits on the
        bash that executes the script file -- "lxc exec VM -- bash -x SCRIPT" --
        exactly as the previous string form produced.
        """
        runner = ["bash", "-x"] if self._xtrace() else ["bash"]
        argv = ["lxc", "exec", self._outer_vm(), "--", *runner, script]
        if args:
            argv.extend(str(args).split())
        return run_streaming_process(argv, timeout=timeout, xtrace=False)

    def get_public_network_cidr(self):
        """Returns the CIDR of the LXD public network (e.g. 10.0.0.0/24) from the outer VM."""
        return self._network_cidr("public")

    def _network_cidr(self, network_type):
        """Returns the CIDR of the LXD network of *network_type* from the outer VM.

        Fetches the raw CSV once and parses the matching row in Python (via
        _parse_network_cidr), replacing the repeated remote grep/cut pipeline used
        by the multi-node bootstrap/join keywords.
        """
        return self._parse_network_cidr(
            self.run_in_vm("lxc network list --format=csv", 30).stdout, network_type
        )

    def get_ceph_conf_value(self, node, key):
        """Returns the value of a ``key = value`` line in *node*'s ceph.conf, or "".

        Fetches the raw ceph.conf from the inner container and extracts the value
        in Python via the pure _ceph_conf_value parser, so the remote command only
        does I/O. Used by the multi-subnet suite to read public_network / mon host.
        """
        text = self.run_in_container_unchecked(node, f"cat {CEPH_CONF}", 30).stdout
        return self._ceph_conf_value(text, key)

    def get_vm_hostname(self):
        """Returns the hostname of the outer VM."""
        return self.run_in_vm("hostname").stdout.strip()

    def get_vm_ip(self):
        """Returns the primary IP of the outer VM (first address from hostname -I)."""
        return self.run_in_vm("hostname -I | cut -d ' ' -f1", 10).stdout.strip()

    # -----------------------------------------------------------------------
    # Pure parsers
    #
    # All @staticmethod with no self / BuiltIn use, so they can be unit-tested
    # without a running Robot context. Each replaces a jq/grep/sed pipeline that
    # previously computed a value inside the remote command; the remote command
    # is reduced to fetching raw output, and the decision is made here in Python.
    # -----------------------------------------------------------------------

    @staticmethod
    def _safe_int(value):
        """Returns int(value) for a digit-only string, else 0.

        Mirrors the original ``int('...') if '...'.isdigit() else 0`` guard so a
        blank or non-numeric remote output yields 0 rather than raising.
        """
        s = str(value).strip()
        return int(s) if s.isdigit() else 0

    @staticmethod
    def _ceph_osd_counts(status_json):
        """Returns (num_up_osds, num_in_osds) parsed from ``ceph -s -f json`` text.

        Replaces the ``... -f json | jq -r '.osdmap.num_up_osds // 0'`` and the
        matching num_in_osds pipelines. Returns (0, 0) on any parse error or a
        missing osdmap, so a poller keeps waiting instead of crashing.
        """
        try:
            data = json.loads(status_json)
        except (ValueError, TypeError):
            return (0, 0)
        osdmap = data.get("osdmap", {})
        return (int(osdmap.get("num_up_osds", 0)), int(osdmap.get("num_in_osds", 0)))

    @staticmethod
    def _rgw_daemon_count(ceph_status_text):
        """Returns the RGW daemon count from human-readable ``ceph -s`` output.

        Replaces ``grep -F "rgw:" | sed -E "s/.* ([0-9]+) daemon.*/\\1/" || echo 0``.
        Finds the services line containing ``rgw:`` and extracts the leading
        daemon count; returns 0 when there is no rgw line.
        """
        for line in ceph_status_text.splitlines():
            if "rgw:" in line:
                m = re.search(r"(\d+)\s+daemon", line)
                return int(m.group(1)) if m else 0
        return 0

    @staticmethod
    def _cephfs_snaps_synced_total(status_json):
        """Returns the total snaps_synced across all peers' mirror_status entries.

        Replaces ``jq '[.peers[].mirror_status | .[] | .snaps_synced // 0] | add // 0'``.
        Both ``peers`` (Go type ``map[string]CephFsReplicationResponsePeerItem``) and
        ``mirror_status`` (Go type ``map[string]CephFsReplicationDirMirrorStatus``) marshal
        to JSON OBJECTS, so each is iterated by VALUE -- matching jq's ``.[]`` -- rather than
        by key. A list form is still accepted for robustness. A null peers/mirror_status map
        (nil Go map) and a null snaps_synced are coerced to 0, mirroring jq's ``// 0``.
        Returns 0 on any parse error.
        """
        try:
            data = json.loads(status_json)
        except (ValueError, TypeError):
            return 0
        total = 0
        peers = data.get("peers", {}) or {}
        peer_items = peers.values() if isinstance(peers, dict) else peers
        for peer in peer_items:
            mirror_status = peer.get("mirror_status", {}) or {}
            if isinstance(mirror_status, dict):
                entries = mirror_status.values()
            else:
                entries = mirror_status
            for entry in (entries or []):
                total += entry.get("snaps_synced") or 0
        return total

    @staticmethod
    def _parse_network_cidr(csv_text, network_type):
        """Returns the CIDR (4th comma-field) of the first LXD network row matching *network_type*.

        Mirrors ``lxc network list --format=csv | grep '<type>' | cut -d, -f4``:
        scan lines for the first one containing network_type, split on commas, and
        return the 4th field (index 3) stripped. Returns "" when no line matches or
        the matching line has fewer than 4 fields.
        """
        for line in csv_text.splitlines():
            if network_type in line:
                fields = line.split(",")
                if len(fields) >= 4:
                    return fields[3].strip()
                return ""
        return ""

    @staticmethod
    def _host_address(cidr, host_offset):
        """Returns the address at *host_offset* hosts into *cidr*'s network, as a string.

        Does arithmetic on an ipaddress network rather than string-appending to the
        gateway (which could overflow an octet, e.g. yield an invalid '10.0.0.1000').
        For '10.0.0.1/24' with host_offset=10 this returns '10.0.0.10' -- matching the
        '.10'-based host convention the suite assigns to the head node. strict=False
        tolerates the host bits set on the LXD gateway CIDR.
        """
        network = ipaddress.ip_network(cidr, strict=False)
        return str(network.network_address + host_offset)

    @staticmethod
    def _ceph_conf_value(conf_text, key):
        """Returns the value of the ``key = value`` line in ceph.conf text, else "".

        ceph.conf carries ``name = value`` lines under section headers; this returns
        the right-hand side of the first line whose key -- the text left of the first
        ``=``, stripped -- equals *key*. Section headers and blank lines have no ``=``
        and are skipped. Returns "" when *key* is absent. Keeps the comma-delimited
        public_network value intact for the multi-subnet suite to compare verbatim.
        """
        for line in conf_text.splitlines():
            if "=" not in line:
                continue
            name, _, value = line.partition("=")
            if name.strip() == key:
                return value.strip()
        return ""

    @staticmethod
    def _last_eth_interface(ip_addr_text):
        """Returns the name of the last eth* interface in ``ip a`` output, else "".

        Replaces the ``ip a | grep ': eth' | tail -n 1 | cut -d@ -f1 | cut -d ' ' -f2``
        pipeline used to find the most recently attached container NIC. Interface
        header lines read ``<index>: <name>[@peer]: <flags> ...`` and are listed by
        ascending ifindex, so the last eth* match is the newest NIC. The veth
        ``@peer`` suffix is dropped, and indented address/link sub-lines are skipped.
        """
        name = ""
        for line in ip_addr_text.splitlines():
            m = re.match(r"\s*\d+:\s+(eth\w*)[@:]", line)
            if m:
                name = m.group(1)
        return name

    @staticmethod
    def _count_configured_disks(disk_list_json, *substrings):
        """Counts ConfiguredDisks whose path contains any of *substrings.

        Mirrors ``microceph disk list --json | jq -r '.ConfiguredDisks[].path' |
        grep -e A -e B -c``: parse the JSON, iterate ``data["ConfiguredDisks"]``,
        and count entries whose ``path`` contains at least one of the substrings.
        Returns 0 on any parse error or when the key is absent.
        """
        try:
            data = json.loads(disk_list_json)
        except (ValueError, TypeError):
            return 0
        count = 0
        for disk in data.get("ConfiguredDisks", []):
            path = disk.get("path", "")
            if any(sub in path for sub in substrings):
                count += 1
        return count

    @staticmethod
    def cluster_list_names(stdout):
        """Returns the member names in ``microceph cluster list -f json`` output.

        Replaces the remote ``... -f json | jq '.[]["name"]' | grep -q <host>`` pipeline: the
        remote command now only fetches the JSON, and callers assert on the returned list, so a
        failed assertion shows the names the cluster reported.
        Raises AssertionError, quoting the start of *stdout*, when it is not valid JSON or not an
        array, and quoting the member when a member has no string ``name``.
        """
        shown = repr(stdout)[:200]
        try:
            members = json.loads(stdout)
        except (ValueError, TypeError) as exc:
            raise AssertionError(f"cluster list output is not valid JSON ({exc}): {shown}")
        if not isinstance(members, list):
            raise AssertionError(f"cluster list JSON is not an array of members: {shown}")
        names = []
        for member in members:
            if not isinstance(member, dict) or not isinstance(member.get("name"), str):
                raise AssertionError(f"cluster list member has no string name: {member!r}")
            names.append(member["name"])
        return names

    @staticmethod
    def _remote_list_has(remote_list_json, field, value):
        """Returns True if any `microceph remote list --json` entry has *field* == *value*.

        Replaces the remote ``... | jq -e 'any(.[]; .<field> == "<value>")'`` decision with a
        pure Python check, so the parse is unit-testable and no jq is needed on the VM/container.
        Returns False on any parse error or a non-list payload.
        """
        try:
            data = json.loads(remote_list_json)
        except (ValueError, TypeError):
            return False
        return any(isinstance(e, dict) and e.get(field) == value for e in (data or []))

    # -----------------------------------------------------------------------
    # Generic poller
    # -----------------------------------------------------------------------

    @staticmethod
    def _poll_until(predicate, attempts, interval, fail_msg, on_fail=None, between=None, raise_on_timeout=True):
        """Call predicate() up to `attempts` times; return on the first truthy result.

        Between probes, run the optional `between` side-effect (a repair step) then
        sleep `interval` (seconds, or a Robot time string like '3s'). On exhaustion run
        the optional `on_fail` diagnostic and, unless raise_on_timeout is False, raise
        AssertionError with `fail_msg`.

        `fail_msg` may be a string or a zero-arg callable evaluated at failure time, so a
        poller can fold the last observed value into the message. `on_fail` runs inside a
        try/except so a diagnostic that itself raises cannot replace the real fail_msg.
        """
        secs = timestr_to_secs(interval) if isinstance(interval, str) else interval
        for _ in range(int(attempts)):
            if predicate():
                return
            if between is not None:
                between()
            time.sleep(secs)
        if on_fail is not None:
            try:
                on_fail()
            except Exception as exc:
                logger.info(f"on_fail diagnostic raised (ignored): {exc}")
        if raise_on_timeout:
            raise AssertionError(fail_msg() if callable(fail_msg) else fail_msg)

    @staticmethod
    def _legacy_cephx_health_is_compatible(health_json):
        """Returns whether health contains only expected legacy-CephX checks.

        A Tentacle cluster with existing pre-AES256K keys is expected to report
        one or more ``AUTH_INSECURE_*`` checks. Some expected service-key checks
        are ``HEALTH_ERR`` while others are ``HEALTH_WARN``; their presence proves
        that old credentials remain in use. Any other check, malformed output, or
        no health check is not a compatible upgrade result.
        """
        try:
            health = json.loads(health_json)
        except (TypeError, ValueError):
            return False

        if health.get("status") not in ("HEALTH_WARN", "HEALTH_ERR"):
            return False

        checks = health.get("checks")
        if not isinstance(checks, dict) or not checks:
            return False

        for name, check in checks.items():
            if not isinstance(name, str) or not name.startswith("AUTH_INSECURE_"):
                return False
            if not isinstance(check, dict) or check.get("severity") not in ("HEALTH_WARN", "HEALTH_ERR"):
                return False

        return True

    @staticmethod
    def _health_is_ok_ignoring(health_json, ignore_checks=()):
        """Returns whether ``ceph health -f json`` output counts as healthy.

        HEALTH_OK always does. HEALTH_WARN does only when every check it carries
        is named in *ignore_checks*. HEALTH_ERR, malformed output, a HEALTH_WARN
        with no checks, or any check outside *ignore_checks* is not healthy.
        """
        try:
            health = json.loads(health_json)
        except (TypeError, ValueError):
            return False
        if not isinstance(health, dict):
            return False

        status = health.get("status")
        if status == "HEALTH_OK":
            return True
        if status != "HEALTH_WARN":
            return False

        checks = health.get("checks")
        if not isinstance(checks, dict) or not checks:
            return False

        return all(name in ignore_checks for name in checks)

    # -----------------------------------------------------------------------
    # VM / cluster pollers (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def wait_for_vm_agent(self, vm_name):
        """Polls lxc exec until the LXD VM agent responds (60 x 5 s = 5 min max)."""
        logger.info(f"Waiting for VM agent in {vm_name}")
        self._poll_until(
            lambda: self._exec(["lxc", "exec", "-n", vm_name, "--", "true"], 15).rc == 0,
            attempts=60,
            interval=5,
            fail_msg=f"VM agent for {vm_name} did not become ready within 5 minutes",
        )

    def wait_for_cluster_health_ok(self, node="", tries=100, interval="3s", ignore_checks=None):
        """Polls microceph.ceph health until HEALTH_OK (tries x interval).

        Pass node= (e.g. node-wrk0) to poll inside that LXD container; omit to run
        directly on the outer VM with sudo. *ignore_checks* names health checks (a
        comma-separated string from Robot, or any iterable) allowed to remain at
        HEALTH_WARN.
        """
        label = "outer VM" if node == "" else node
        logger.console(f"[health] Waiting for HEALTH_OK ({label})...")
        last_health = [""]
        if ignore_checks is None:
            ignored = frozenset()
        elif isinstance(ignore_checks, str):
            ignored = frozenset(name.strip() for name in ignore_checks.split(",") if name.strip())
        else:
            ignored = frozenset(ignore_checks)
        fmt = ["-f", "json"] if ignored else []

        def predicate():
            if node == "":
                out = self.run_in_vm(" ".join(["sudo microceph.ceph health"] + fmt), 30, quiet=True).stdout
            else:
                out = self.exec_in_container(node, "microceph.ceph", "health", *fmt, timeout=30, quiet=True).stdout
            last_health[0] = out.strip()
            if ignored:
                return self._health_is_ok_ignoring(last_health[0], ignored)
            return last_health[0] == "HEALTH_OK"

        def on_fail():
            # Non-raising diagnostic dump (shown on the console) so the real fail_msg survives.
            if node == "":
                self.run_in_vm("sudo microceph.ceph -s", 30)
            else:
                self.run_in_container_unchecked(node, "microceph.ceph -s", 30)

        def succeeded():
            logger.console("[health] HEALTH_OK")

        # _poll_until does not signal success vs return, so emit the success
        # console line from a wrapping predicate when the check first passes.
        def predicate_with_log():
            ok = predicate()
            if ok:
                succeeded()
            return ok

        self._poll_until(
            predicate_with_log,
            attempts=tries,
            interval=interval,
            fail_msg=lambda: f"Cluster did not reach HEALTH_OK (last: {last_health[0] or 'no output'})",
            on_fail=on_fail,
        )

    def wait_for_legacy_cephx_compatibility(self, node=HEAD_NODE, tries=100, interval="3s"):
        """Waits until only expected legacy-CephX health checks remain on *node*."""
        logger.console(f"[health] Waiting for legacy CephX compatibility ({node})...")
        last_health = [""]

        def predicate():
            result = self.exec_in_container(
                node, "microceph.ceph", "health", "detail", "-f", "json", timeout=30, quiet=True
            )
            last_health[0] = result.stdout.strip()
            compatible = result.rc == 0 and self._legacy_cephx_health_is_compatible(last_health[0])
            if compatible:
                logger.console("[health] Legacy CephX checks are the only remaining health checks")
            return compatible

        def on_fail():
            self.run_in_container_unchecked(node, "microceph.ceph health detail", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=interval,
            fail_msg=lambda: (
                "Cluster did not reach the expected legacy CephX-only health state "
                f"(last: {last_health[0] or 'no output'})"
            ),
            on_fail=on_fail,
        )

    def poll_ceph_status_contains(self, substring, tries=16, sleep="15s"):
        """Polls ceph status on the outer VM until the output contains *substring*."""
        attempt = [0]

        def predicate():
            out = self.run_in_vm("sudo microceph.ceph status", 30, quiet=True).stdout
            logger.info(f"Attempt {attempt[0]}: {out}")
            if substring in out:
                logger.console(f"[status] PASS: '{substring}' found (attempt {attempt[0]})")
                attempt[0] += 1
                return True
            attempt[0] += 1
            return False

        self._poll_until(
            predicate,
            attempts=tries,
            interval=sleep,
            fail_msg=f"ceph status never contained '{substring}' after {tries} attempts",
        )

    def wait_for_n_nodes_in_cluster(self, n, head_node=HEAD_NODE):
        """Polls microceph status on *head_node* until at least *n* nodes appear (8 x 2 s)."""
        last_count = [0]

        def predicate():
            status = self.exec_in_container(head_node, "microceph", "status", timeout=30, quiet=True).stdout
            last_count[0] = len(re.findall(r"^- node", status, re.M))
            return last_count[0] >= int(n)

        def on_fail():
            self.run_in_container_unchecked(head_node, "microceph status", 30)

        self._poll_until(
            predicate,
            attempts=8,
            interval=2,
            fail_msg=lambda: f"Cluster did not reach {n} node(s) after 16 s (last saw {last_count[0]})",
            on_fail=on_fail,
        )

    def wait_for_pool_crush_rule(self, rule_id, tries=30):
        """Polls osd pool ls detail until at least one pool carries crush_rule *rule_id* (30 x 2 s)."""
        logger.console(f"[crush] Waiting for pool with crush_rule {rule_id}...")
        ls_cmd = "microceph.ceph osd pool ls detail 2>/dev/null || true"

        def predicate():
            if f"crush_rule {rule_id}" in self.run_in_container_unchecked(HEAD_NODE, ls_cmd, 30, quiet=True).stdout:
                logger.console(f"[crush] Found pool with crush_rule {rule_id}")
                return True
            return False

        def on_fail():
            # Diagnostic on timeout: omit 2>/dev/null (which the predicate's ls_cmd carries)
            # so ceph's error output is visible in the failure log.
            self.run_in_container_unchecked(HEAD_NODE, "microceph.ceph osd pool ls detail || true", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=2,
            fail_msg=f"No pool reached crush_rule {rule_id} after {tries} tries",
            on_fail=on_fail,
        )

    def node_is_in_mon_list(self, node, head_node=HEAD_NODE):
        """Returns "yes" if *node* appears in the mon daemons line of ceph -s via *head_node*.

        Callers compare the result string against "yes", so the literal "yes"/"no"
        return contract is preserved.
        """
        status = self.exec_in_container(head_node, "microceph.ceph", "-s", timeout=30).stdout
        if re.search(rf"mon: .*daemons.*{re.escape(node)}", status):
            return "yes"
        return "no"

    # -----------------------------------------------------------------------
    # RGW pollers
    # -----------------------------------------------------------------------

    def wait_for_rgw(self, expect, tries=8):
        """Polls until at least *expect* RGW daemons are running on the outer VM."""
        logger.console(f"[rgw] Waiting for {expect} RGW daemon(s)...")
        last_count = [0]

        def predicate():
            text = self.run_in_vm("sudo microceph.ceph -s", 30, quiet=True).stdout
            last_count[0] = self._rgw_daemon_count(text)
            if last_count[0] >= int(expect):
                logger.console(f"[rgw] Found {last_count[0]} RGW daemon(s)")
                return True
            return False

        def on_fail():
            self.run_in_vm("sudo microceph.ceph -s", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=lambda: f"Never reached {expect} RGW daemon(s) (last saw {last_count[0]})",
            on_fail=on_fail,
        )

    def wait_for_rgw_on_head_node(self, expect, tries=20):
        """Polls until at least *expect* RGW daemons are running on node-wrk0."""
        logger.console(f"[rgw] Waiting for {expect} RGW daemon(s) on node-wrk0...")
        last_count = [0]

        def predicate():
            text = self.exec_in_container(HEAD_NODE, "microceph.ceph", "-s", timeout=30, quiet=True).stdout
            last_count[0] = self._rgw_daemon_count(text)
            if last_count[0] >= int(expect):
                logger.console(f"[rgw] Found {last_count[0]} RGW daemon(s) on node-wrk0")
                return True
            return False

        def on_fail():
            self.run_in_container_unchecked(HEAD_NODE, "microceph.ceph -s", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=lambda: f"Never reached {expect} RGW daemon(s) on head node (last saw {last_count[0]})",
            on_fail=on_fail,
        )

    def wait_for_rgw_ssl_port(self, host="localhost", port=443, tries=60):
        """Polls until the RGW SSL endpoint on *host*:*port* serves a certificate."""
        logger.console(f"[rgw] Waiting for RGW SSL on {host}:{port}...")

        def predicate():
            out = self.run_in_vm(f"echo | openssl s_client -connect {host}:{port} 2>/dev/null", 15, quiet=True).stdout
            return "BEGIN CERTIFICATE" in out

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=f"RGW SSL never started on {host}:{port}",
        )

    def get_rgw_ssl_cn(self, host="localhost", port=443):
        """Returns the certificate CN served by the RGW SSL endpoint on *host*:*port*."""
        subject = self.run_in_vm(
            f"echo | openssl s_client -connect {host}:{port} 2>/dev/null | "
            f"openssl x509 -noout -subject 2>/dev/null",
            30,
        ).stdout
        m = re.search(r"CN\s*=\s*(.+)", subject)
        return m.group(1).strip() if m else ""

    def read_base64_file_from_container(self, container, path):
        """Returns the base64-encoded (no line wrapping) contents of *path* inside *container*."""
        # argv via exec_in_container (shell=False): *path* is passed as a positional, so a
        # space or shell metacharacter in it cannot be reinterpreted by an inner shell.
        # Non-raising (check=False), matching the previous run_in_container_unchecked call.
        return self.exec_in_container(container, "sudo", "base64", "-w0", path, timeout=30, quiet=True).stdout.strip()

    # -----------------------------------------------------------------------
    # OSD pollers
    # -----------------------------------------------------------------------

    def wait_for_osd_count(self, expected_count, tries=10):
        """Polls until num_in_osds >= *expected_count* on the outer VM."""
        logger.console(f"[osd] Waiting for {expected_count} OSD(s) on outer VM...")

        last_in = [0]

        def predicate():
            out = self.run_in_vm("sudo microceph.ceph -s -f json 2>/dev/null", 30, quiet=True).stdout
            _, last_in[0] = self._ceph_osd_counts(out)
            if last_in[0] >= int(expected_count):
                logger.console(f"[osd] Found {last_in[0]} OSD(s)")
                return True
            return False

        def on_fail():
            self.run_in_vm("sudo microceph.ceph -s", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=lambda: f"Never reached {expected_count} OSD(s) on outer VM (last saw {last_in[0]} in)",
            on_fail=on_fail,
        )
        # Show the resulting cluster state on the console once the count is reached.
        self.run_in_vm("sudo microceph.ceph -s", 30)

    def wait_for_osd_count_up_in(self, expected_count, tries=24):
        """Polls until BOTH num_up_osds AND num_in_osds >= *expected_count* on the outer VM.

        Mirrors bash wait_for_osds_up_in: an OSD that is "in" but not "up" (e.g. a
        LUKS volume that failed to reopen after a restart) must NOT satisfy this gate.
        """
        logger.console(f"[osd] Waiting for {expected_count} OSD(s) up AND in on outer VM...")

        last = {"up": 0, "in": 0}

        def predicate():
            out = self.run_in_vm("sudo microceph.ceph -s -f json 2>/dev/null", 30, quiet=True).stdout
            last["up"], last["in"] = self._ceph_osd_counts(out)
            if last["up"] >= int(expected_count) and last["in"] >= int(expected_count):
                logger.console(f"[osd] Found {last['up']} up / {last['in']} in OSD(s)")
                return True
            return False

        def on_fail():
            self.run_in_vm("sudo microceph.ceph -s", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=lambda: (
                f"Never reached {expected_count} OSD(s) up AND in on outer VM "
                f"(last saw {last['up']} up / {last['in']} in)"
            ),
            on_fail=on_fail,
        )
        self.run_in_vm("sudo microceph.ceph -s", 30)

    def wait_for_osd_count_head(self, expected_count, tries=20):
        """Polls until num_in_osds >= *expected_count* via node-wrk0.

        The JSON is fetched through the outer VM's lxc exec (jq is not used inside
        the container) so it works regardless of container tool availability.
        """
        logger.console(f"[osd] Waiting for {expected_count} OSD(s) on node-wrk0...")

        last_in = [0]

        def predicate():
            out = self.exec_in_container(HEAD_NODE, "microceph.ceph", "-s", "-f", "json", timeout=30, quiet=True).stdout
            _, last_in[0] = self._ceph_osd_counts(out)
            if last_in[0] >= int(expected_count):
                logger.console(f"[osd] Found {last_in[0]} OSD(s)")
                return True
            return False

        def on_fail():
            self.run_in_container_unchecked(HEAD_NODE, "microceph.ceph -s", 30)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=lambda: f"Never reached {expected_count} OSD(s) on node-wrk0 (last saw {last_in[0]} in)",
            on_fail=on_fail,
        )
        self.run_in_container_unchecked(HEAD_NODE, "microceph.ceph -s", 30)

    # -----------------------------------------------------------------------
    # CephFS replication pollers
    # -----------------------------------------------------------------------

    def wait_for_cephfs_replication_list_non_empty(self, node, vol, attempts=50):
        """Polls until the CephFS replication list for *vol* on *node* has a non-empty entry.

        JSON parsing and the present-and-non-empty check are delegated to
        cephfs_replication.py, so an absent volume key counts as "not present yet"
        (keep polling) rather than success.
        """
        def predicate():
            out = self.exec_in_container(node, "sudo", "microceph", "replication", "list", "cephfs", "--json", timeout=30, quiet=True).stdout
            return cephfs_replication_list_has_volume(out, vol)

        self._poll_until(
            predicate,
            attempts=attempts,
            interval=5,
            fail_msg=f"CephFS replication list for {vol} still empty or absent after {attempts} attempts",
        )

    def wait_for_cephfs_snaps_synced(self, node, vol, threshold, attempts=100):
        """Polls until total snaps_synced for volume *vol* on *node* reaches *threshold*."""
        def predicate():
            out = self.exec_in_container(node, "microceph", "replication", "status", "cephfs", vol, "--json", timeout=30, quiet=True).stdout
            return self._cephfs_snaps_synced_total(out) >= int(threshold)

        self._poll_until(
            predicate,
            attempts=attempts,
            interval=5,
            fail_msg=f"CephFS snaps_synced for {vol} never reached {threshold} after {attempts} attempts",
        )

    # -----------------------------------------------------------------------
    # File / snap-mount helpers
    # -----------------------------------------------------------------------

    def read_file_in_vm(self, path):
        """Returns the ExecResult of running cat *path* on the outer VM.

        Returns the result OBJECT (not just stdout): callers read ${result.stdout.strip()}.
        """
        return self.run_in_vm(f"cat {path}", 10)

    def ensure_snap_mount_healthy(self, container):
        """Verifies the pre-baked microceph snap squashfs mount is alive in *container*, repairing it if not.

        Containers cloned from the pre-baked image mount /snap/microceph/x1 via
        squashfuse at boot, and that FUSE mount intermittently comes up dead
        ("transport endpoint is not connected"), which breaks every subsequent
        snap command. Restarting the mount unit re-establishes it. _poll_until
        checks first, then runs the repair (between) and sleeps, matching the
        original check-then-repair-then-sleep ordering.
        """
        def predicate():
            return self.run_in_container_unchecked(container, f"test -r {SNAP_META_PATH}", 15, quiet=True).rc == 0

        attempt = [0]

        def between():
            attempt[0] += 1
            logger.console(
                f"[install] microceph snap mount broken on {container} (attempt {attempt[0]}); "
                "restarting mount unit"
            )
            self.run_in_container_unchecked(
                container,
                f"umount -l {SNAP_REVISION_DIR} 2>/dev/null; systemctl restart {SNAP_MOUNT_UNIT}",
                30,
            )

        self._poll_until(
            predicate,
            attempts=6,
            interval=3,
            fail_msg=f"microceph snap mount never became healthy on {container}",
            between=between,
        )

    # -----------------------------------------------------------------------
    # Lifecycle / distribution / teardown (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def _repo_root(self):
        """Returns the repository root from the Robot ${REPO_ROOT} variable."""
        return BuiltIn().get_variable_value("${REPO_ROOT}")

    def _snap_path(self):
        """Returns the configured snap path from ${SNAP_PATH}, or "" when unset."""
        return BuiltIn().get_variable_value("${SNAP_PATH}", "") or ""

    def _lxc_file_push(self, src, dest, timeout, errlabel, *, private=False):
        """Push a file, optionally root-owned mode0600 for private guest inputs.

        Confined root cannot use DAC bypass to read a foreign-owned private file.
        Unrelated uploads retain LXD's default ownership and mode behavior.
        """
        argv = ["lxc", "file", "push"]
        if private:
            argv.extend(["--uid=0", "--gid=0", "--mode=0600"])
        res = self._exec(argv + [src, dest], timeout)
        if res.rc != 0:
            raise AssertionError(f"Failed to {errlabel}: {res.stderr}")
        return res

    @staticmethod
    def _csv_lists_instance(csv_output, instance):
        """Returns True when `lxc list --format csv` output still lists *instance*.

        Pure helper for the delete-then-wait logic: the first CSV column is the
        instance name, so any line naming *instance* means it is still present.
        """
        for line in (csv_output or "").splitlines():
            if line.split(",", 1)[0].strip() == instance:
                return True
        return False

    def _lxc_instance_exists(self, instance):
        """Returns True when `lxc list` still shows *instance*.

        A failed or timed-out `lxc list` (res.rc != 0) leaves the instance's
        real state unknown, so this fails closed and returns True ("still
        there") rather than open -- callers keep waiting instead of treating
        an unanswered probe as proof the instance is gone and relaunching
        into one that may still be live.
        """
        res = self._exec(["lxc", "list", instance, "--format", "csv", "-c", "n"], 30)
        if res.rc != 0:
            return True
        return self._csv_lists_instance(res.stdout, instance)

    def _delete_instance_synced(self, instance):
        """Force-deletes *instance* and polls `lxc list` until it is really gone.

        The delete's return code is checked and logged (a delete of a
        not-yet-created or already-gone instance is expected and harmless), and
        the instance is not considered deleted until `lxc list` stops naming it
        -- a delete can return while the instance still exists, which is what
        makes an immediate relaunch fail with "Instance already exists". If a
        probe still finds the instance listed (for example because it was busy
        with a server-side create when the delete was issued), the delete is
        re-issued between probes rather than only ever waiting on the one
        attempt already made.
        """
        def delete():
            res = self._exec(["lxc", "delete", "--force", instance], 60)
            if res.rc != 0:
                logger.console(f"[setup] lxc delete --force {instance} rc={res.rc}: {res.stderr.strip()}")

        def on_fail():
            res = self._exec(["lxc", "list", instance], 30)
            logger.console(res.stdout or res.stderr or "")

        delete()
        self._poll_until(
            lambda: not self._lxc_instance_exists(instance),
            attempts=10,
            interval=6,
            fail_msg=f"{instance} still listed by lxc after delete",
            on_fail=on_fail,
            between=delete,
        )

    def launch_owned_test_vm(self, vm_name, owner, image="ubuntu:26.04",
                             disk_size="20GiB", memory="3GiB", cpu=2,
                             storage_pool="default", data_volume=""):
        """Create one tagged VM without deleting/retrying an existing allocation.

        Optional data_volume is an already-created persistent block volume.
        The caller owns tagged-resource teardown, including a failed start.
        """
        res = self._exec(["lxc", "list", "local:", vm_name, "--project", "default",
                          "--format", "csv", "-c", "n"], 30)
        if res.rc != 0 or self._csv_lists_instance(res.stdout, vm_name):
            raise AssertionError(f"Refusing VM launch: {vm_name} exists or its state is unknown")
        if not owner:
            raise AssertionError("An explicit test owner is required")
        target = f"local:{vm_name}"
        commands = [["lxc", "init", image, target, "--vm", "--project", "default",
                     "--storage", storage_pool, "-c", f"limits.cpu={cpu}",
                     "-c", f"limits.memory={memory}", "-d", f"root,size={disk_size}",
                     "-c", f"user.microceph-test-owner={owner}"]]
        if data_volume:
            commands.append(["lxc", "config", "device", "add", target, "test-data", "disk",
                             "--project", "default", f"pool={storage_pool}", f"source={data_volume}"])
        commands.append(["lxc", "start", target, "--project", "default"])
        for argv in commands:
            res = self._exec(argv, 300)
            if res.rc != 0:
                raise AssertionError(f"Owned VM setup failed for {vm_name}: {res.stderr}")
        self.wait_for_vm_agent(target)
        res = self._exec(["lxc", "exec", "-n", target, "--project", "default", "--",
                          "cloud-init", "status", "--wait"], 300)
        if res.rc != 0:
            raise AssertionError(f"cloud-init failed in {vm_name}: {res.stderr}")

    def launch_outer_test_vm(self, vm_name=None, disk_size=None, enable_nesting=False):
        """Launches the LXD VM used as the test boundary, deleting any pre-existing instance."""
        vm_name = vm_name or BuiltIn().get_variable_value("${OUTER_VM}", "microceph-test-vm")
        disk_size = disk_size or BuiltIn().get_variable_value("${OUTER_VM_DISK}", "50GiB")
        # enable_nesting is accepted for API parity but is currently unused (the
        # original keyword body ignores it).
        cpu = BuiltIn().get_variable_value("${OUTER_VM_CPU}", "4")
        memory = BuiltIn().get_variable_value("${OUTER_VM_MEMORY}", "6GiB")
        image = BuiltIn().get_variable_value("${OUTER_VM_IMAGE}", "ubuntu:24.04")
        # Teardown must use the requested name if deletion, launch, or readiness
        # fails; leaving the old name here could destroy an unrelated VM.
        BuiltIn().set_suite_variable("${OUTER_VM}", vm_name)
        self._launch_vm_instance(vm_name, disk_size, cpu, memory, image)

    def _launch_vm_instance(self, vm_name, disk_size, cpu, memory, image):
        """Launches one LXD VM (delete-first, 3 attempts) and waits for agent + cloud-init.

        Shared by Launch Outer Test VM (single-boundary suites) and
        Launch Guest Test VM (multi-VM suites); it never touches ${OUTER_VM}.
        """
        self.require_host_commands("lxc")
        logger.console(f"\n[setup] Deleting pre-existing VM {vm_name} (if any)...")
        self._delete_instance_synced(vm_name)
        logger.console(f"[setup] Launching VM {vm_name} (disk={disk_size})...")
        argv = [
            "lxc", "launch", image, vm_name, "--vm",
            "-c", f"limits.cpu={cpu}",
            "-c", f"limits.memory={memory}",
            "-d", f"root,size={disk_size}",
        ]
        for attempt in range(3):
            res = self._exec(argv, 300)
            if res.rc == 0:
                break
            logger.console(f"[setup] Launch attempt {attempt} failed (rc={res.rc}), retrying in 30s...")
            # A timed-out launch (rc 124) may still have created the instance
            # server-side, so check lxc list for it before deleting (a failed
            # lxc list now counts as "exists", so the delete is attempted); a
            # non-timeout failure keeps the original unconditional delete.
            if res.rc != 124 or self._lxc_instance_exists(vm_name):
                if attempt == 2:
                    # Don't let a cleanup failure on the last attempt mask the
                    # "Failed to launch VM" error raised right below.
                    try:
                        self._delete_instance_synced(vm_name)
                    except AssertionError as exc:
                        logger.console(f"[setup] Cleanup after final launch attempt failed (ignored): {exc}")
                else:
                    self._delete_instance_synced(vm_name)
            if attempt == 2:
                raise AssertionError(f"Failed to launch VM {vm_name} after 3 attempts: {res.stderr}")
            time.sleep(30)
        logger.console(f"[setup] Waiting for VM agent in {vm_name}...")
        self.wait_for_vm_agent(vm_name)
        logger.console(f"[setup] Waiting for cloud-init in {vm_name}...")
        res = self._exec(["lxc", "exec", "-n", vm_name, "--", "cloud-init", "status", "--wait"], 300)
        if res.rc != 0:
            raise AssertionError(f"cloud-init failed in {vm_name}: {res.stderr}")
        logger.console(f"[setup] VM {vm_name} ready.")

    def restart_outer_test_vm(self):
        """Restart only this suite's VM and verify a new boot after agent recovery."""
        before = self.run_in_vm_and_check("cat /proc/sys/kernel/random/boot_id").stdout.strip()
        vm = self._outer_vm()
        result = self._exec(["lxc", "restart", vm], 180)
        if result.rc != 0:
            raise AssertionError(f"Failed to restart {vm}: {result.stderr}")
        self.wait_for_vm_agent(vm)
        after = self.run_in_vm_and_check("cat /proc/sys/kernel/random/boot_id").stdout.strip()
        if after == before:
            raise AssertionError(f"Restart of {vm} did not change boot ID")
        return after

    # -----------------------------------------------------------------------
    # Guest-VM lifecycle (multi-VM RGW placement suite)
    #
    # The multi-VM suite runs three sibling LXD VMs as real independent
    # cluster members, so an unreachable member is an unreachable machine.
    # Guests are bounded (${RGW_VM_CPU}/${RGW_VM_MEMORY}/${RGW_VM_DISK}) and
    # are launched sequentially to keep peak host resource use flat.
    # -----------------------------------------------------------------------

    def launch_guest_test_vm(self, vm_name, disk_size=None, cpu=None, memory=None, image=None):
        """Launches a named guest LXD VM with bounded, overridable resources.

        Defaults come from ${RGW_VM_DISK}/${RGW_VM_CPU}/${RGW_VM_MEMORY} so a
        small tooling host can size all guests at once from the command line.
        """
        disk_size = disk_size or BuiltIn().get_variable_value("${RGW_VM_DISK}", "6GiB")
        cpu = cpu or BuiltIn().get_variable_value("${RGW_VM_CPU}", "2")
        memory = memory or BuiltIn().get_variable_value("${RGW_VM_MEMORY}", "2GiB")
        image = image or BuiltIn().get_variable_value("${OUTER_VM_IMAGE}", "ubuntu:24.04")
        self._launch_vm_instance(vm_name, disk_size, cpu, memory, image)

    @staticmethod
    def _named_vm_stopped(raw, vm_name):
        """Requires the named VM, not a similarly named match, to be stopped."""
        instances = json.loads(raw)
        return isinstance(instances, list) and any(
            isinstance(instance, dict)
            and instance.get("name") == vm_name
            and instance.get("status") == "Stopped"
            for instance in instances
        )

    def stop_named_vm(self, vm_name):
        """Force-stops a named guest VM and verifies the offline precondition."""
        logger.console(f"[vm] Stopping {vm_name}...")
        res = self._exec(["lxc", "stop", vm_name, "--force"], 60)
        if res.rc != 0:
            raise AssertionError(f"failed to stop {vm_name} (rc={res.rc}): {res.stderr}")
        # LXD stop is synchronous; its completed operation must leave this VM stopped.
        res = self._exec(["lxc", "list", vm_name, "--format", "json"], 30)
        if res.rc != 0:
            raise AssertionError(f"failed to inspect stopped VM {vm_name}: {res.stderr}")
        if not self._named_vm_stopped(res.stdout, vm_name):
            raise AssertionError(f"{vm_name} is not stopped after lxc stop")

    def start_named_vm(self, vm_name):
        """Starts a previously stopped guest VM and waits for its agent."""
        logger.console(f"[vm] Starting {vm_name}...")
        res = self._exec(["lxc", "start", vm_name], 120)
        if res.rc != 0:
            raise AssertionError(f"failed to start {vm_name}: {res.stderr}")
        self.wait_for_vm_agent(vm_name)

    def teardown_named_vms(self, *vm_names):
        """Always-run teardown for guest-VM suites: diagnostics on failure, then delete.

        Diagnostics only stream when the suite failed, mirroring
        teardown_microceph_environment; stop/delete failures are best-effort
        per VM so one wedged guest cannot leak the others.
        """
        for vm_name in vm_names:
            if self._suite_failed():
                try:
                    self.run_in_vm(
                        "sudo microceph status 2>/dev/null || true; "
                        "sudo microceph.ceph -s 2>/dev/null || true; "
                        "sudo snap logs microceph -n 100 2>/dev/null || true",
                        60, vm_name=vm_name,
                    )
                except Exception as exc:
                    logger.warn(f"diagnostics on {vm_name} failed (continuing): {exc}")
            self._exec(["lxc", "stop", vm_name, "--force"], 60)
            self._exec(["lxc", "delete", vm_name, "--force"], 60)
        logger.console(f"[teardown] guest VMs destroyed: {', '.join(vm_names)}")

    def _copy_files_to_vm(self, manifest):
        """Pushes each (src_rel_to_repo, dest_on_vm, chmod_x) entry of *manifest* into the outer VM."""
        repo, vm = self._repo_root(), self._outer_vm()
        exec_paths = []
        for src_rel, dest, make_exec in manifest:
            self._lxc_file_push(f"{repo}/{src_rel}", f"{vm}{dest}", 60, f"copy {os.path.basename(src_rel)}")
            if make_exec:
                exec_paths.append(dest.replace("/root", "~", 1))
        # Single combined chmod (mirrors the pre-refactor `chmod +x ~/a ~/b`) instead of one per file.
        if exec_paths:
            self.run_in_vm_and_check(f"chmod +x {' '.join(exec_paths)}")

    def copy_scripts_to_vm(self):
        """Copies actionutils.sh and adoptutils.sh to ~/ in the outer VM."""
        logger.console(f"[setup] Copying scripts to {self._outer_vm()}...")
        self._copy_files_to_vm(HARNESS_SCRIPTS)
        logger.info(f"Scripts copied to {self._outer_vm()}")

    def copy_snap_to_vm(self, snap_path=None, vm_name=None):
        """Copies the snap to ~/microceph_0_amd64.snap inside the outer VM (or vm_name)."""
        snap_path = snap_path or self._snap_path()
        if not snap_path:
            logger.warn("SNAP_PATH not set - skipping snap copy")
            return
        # SNAP_PATH may be a glob (CI passes '/home/runner/*.snap'). lxc file push runs
        # with shell=False, so it cannot expand a glob
        # `Run Process lxc file push ${snap_path}` keyword did -- resolve it here.
        # sorted() mirrors shell glob ordering when more than one snap matches.
        matches = sorted(glob.glob(os.path.expanduser(snap_path)))
        if matches:
            snap_path = matches[0]
        vm = vm_name or self._outer_vm()
        logger.console(f"[setup] Copying snap to {vm} (this may take a minute)...")
        self._lxc_file_push(
            snap_path, f"{vm}/root/{SNAP_DEST_NAME}",
            120, "push snap",
        )
        logger.info(f"Snap pushed to {vm}:/root/{SNAP_DEST_NAME}")

    def copy_source_to_vm(self):
        """Copies the repository source tree into ~/microceph/ inside the outer VM via git archive."""
        # The inner `bash -c` runs INSIDE the VM for ~ expansion + the tar pipe;
        # that part is irreducible. The host side uses a Popen pipeline so no host
        # shell interprets the command.
        git = subprocess.Popen(["git", "archive", "HEAD"], cwd=self._repo_root(), stdout=subprocess.PIPE)
        try:
            res = subprocess.run(
                ["lxc", "exec", self._outer_vm(), "--", "bash", "-c", "mkdir -p ~/microceph && tar -xf - -C ~/microceph"],
                stdin=git.stdout, capture_output=True, text=True, timeout=120,
            )
        finally:
            # Always close our read end and reap git, even if the tar side raised
            # (e.g. TimeoutExpired): closing the pipe makes git see EPIPE and exit,
            # so it cannot leak as an orphan with an open pipe. Bound the wait so a
            # wedged git cannot hang the teardown.
            git.stdout.close()
            try:
                git.wait(timeout=10)
            except subprocess.TimeoutExpired:
                git.kill()
                git.wait()
        # Check git before tar: a non-zero git archive can write a partial stream that
        # tar still unpacks "successfully", silently copying an incomplete source tree.
        if git.returncode != 0:
            raise AssertionError(f"git archive failed (rc={git.returncode}) while copying source to VM")
        if res.returncode != 0:
            raise AssertionError(f"Failed to copy source: {res.stderr}")
        logger.info(f"Source code copied to {self._outer_vm()}:/root/microceph")

    def copy_dsl_test_script_to_vm(self):
        """Copies the DSL functional test script (test_dsl_functest.sh) into the outer VM."""
        self._copy_files_to_vm(DSL_SCRIPTS)
        logger.info(f"test_dsl_functest.sh copied to {self._outer_vm()}")

    def copy_hurl_files_to_vm(self):
        """Copies all hurl test files from tests/hurl/ into ~/tests/hurl/ on the outer VM."""
        repo = self._repo_root()
        vm = self._outer_vm()
        self.run_in_vm_and_check("mkdir -p ~/tests/hurl")
        for f in HURL_FILES:
            self._lxc_file_push(
                f"{repo}/tests/hurl/{f}", f"{vm}/root/tests/hurl/{f}",
                60, f"copy {f}",
            )
        logger.info(f"Hurl files copied to {vm}:~/tests/hurl/")

    def collect_microceph_diagnostics(self):
        """Collects diagnostics from the outer VM and any inner nodes; errors are ignored.

        On a failed suite the diagnostics stream to the console (quiet=False) so the failure
        is triageable from the live log without downloading log.html; on a green run they go
        to log.html only, so the console is not flooded with a 200-line snap-logs dump.
        """
        quiet = not self._suite_failed()
        self.run_in_vm("sudo microceph status 2>/dev/null || true", quiet=quiet)
        self.run_in_vm("sudo microceph.ceph -s 2>/dev/null || true", quiet=quiet)
        self.run_in_vm("sudo snap logs microceph -n 200 2>/dev/null || true", quiet=quiet)
        nodes = self.run_in_vm("lxc ls -c n --format csv 2>/dev/null || true", 30, quiet=True)
        for line in nodes.stdout.strip().split("\n"):
            node = line.strip()
            if not node:
                continue
            self.run_in_container_unchecked(
                node,
                "microceph status; microceph.ceph -s; snap logs microceph -n 200; "
                "tail -n 50 /var/snap/microceph/common/logs/ganesha/ganesha.log 2>/dev/null",
                60,
                quiet=quiet,
            )

    def destroy_lxd_instances(self):
        """Force-stops and force-deletes the outer VM."""
        vm = self._outer_vm()
        logger.info(f"Destroying outer VM: {vm}")
        self._exec(["lxc", "stop", vm, "--force"], 60)
        self._exec(["lxc", "delete", vm, "--force"], 60)
        logger.info(f"Outer VM {vm} destroyed")

    def detach_loop_devices(self):
        """Detaches leftover mctest- loop devices on the host (best-effort)."""
        self._exec(
            ["bash", "-c", "losetup -a | grep -E 'mctest-' | cut -d: -f1 | xargs -r losetup -d 2>/dev/null || true"],
            60,
        )

    def teardown_microceph_environment(self):
        """Always-run suite teardown: collect diagnostics then destroy VM.

        A swallowed step failure is logged rather than dropped silently, so an incomplete
        teardown leaves a trace instead of vanishing.
        """
        for step in (self.collect_microceph_diagnostics, self.destroy_lxd_instances, self.detach_loop_devices):
            try:
                step()
            except Exception as exc:
                logger.warn(f"Teardown step {step.__name__} failed (continuing): {exc}")

    # -----------------------------------------------------------------------
    # Single-node MicroCeph setup (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def install_tools(self, vm_name=None):
        """Installs s3cmd and jq on the outer VM (or vm_name)."""
        logger.console("[setup] Installing tools (s3cmd, jq)...")
        self.probe_instance_network(vm_name=vm_name)
        self.apt_update(vm_name=vm_name)
        self.apt_install(VM_APT_TOOLS, vm_name=vm_name)

    def prepare_snapd_for_local_snap(self, container="", channel=None, vm_name=None):
        """Opt in to a snapd channel inside the test guest, never on the host.

        CI sets MICROCEPH_TEST_SNAPD_CHANNEL for artifacts whose minimum snapd
        version is not stable yet. Store-snap baseline installs are unchanged.
        """
        if channel is None:
            channel = os.environ.get("MICROCEPH_TEST_SNAPD_CHANNEL", "")
        if not channel:
            return
        if container:
            execute = lambda cmd, timeout: self.run_in_container_unchecked(container, cmd, timeout, quiet=True)
            install = lambda cmd: self.run_in_container_with_snap_retry(container, cmd, 300)
        elif vm_name is not None:
            execute = lambda cmd, timeout: self.run_in_vm(cmd, timeout, quiet=True, vm_name=vm_name)
            install = lambda cmd: self.run_in_vm_with_snap_retry(cmd, 300, vm_name=vm_name)
        else:
            execute = lambda cmd, timeout: self.run_in_vm(cmd, timeout, quiet=True)
            install = lambda cmd: self.run_in_vm_with_snap_retry(cmd, 300)
        ready = execute("sudo snap wait system seed.loaded", 300)
        if ready.rc != 0:
            raise AssertionError(f"Guest snapd seeding failed: {ready.stderr}")
        present = execute("sudo snap list snapd", 30)
        if present.rc not in (0, 1):
            raise AssertionError(f"Cannot inspect guest snapd: {present.stderr}")
        action = "refresh" if present.rc == 0 else "install"
        install(f"sudo snap {action} snapd --channel={shlex.quote(channel)}")

    def install_microceph_from_local_snap(self, snap_path=None, vm_name=None, snapd_channel=None):
        """Installs the locally-built snap and connects all interfaces (except dm-crypt)."""
        snap_path = snap_path or self._snap_path()
        if not snap_path:
            logger.warn("SNAP_PATH not set - skipping MicroCeph snap installation")
            return
        # snap_path only gates the skip above; the install uses the ~/microceph_*.snap
        # glob below, so the argument value is otherwise unused.
        logger.console("[install] Installing MicroCeph snap...")
        if vm_name is None:
            self.prepare_snapd_for_local_snap(channel=snapd_channel)
        else:
            self.prepare_snapd_for_local_snap(channel=snapd_channel, vm_name=vm_name)
        self.run_in_vm_and_check("sudo snap install core26 || true", 120, vm_name=vm_name)
        # The core26 prefetch above tolerates failure, so a transient store error
        # resurfaces here as 'cannot install snap base "core26": ...' and is retried.
        self.run_in_vm_with_snap_retry(f"sudo snap install --dangerous {LOCAL_SNAP_GLOB}", 600, vm_name=vm_name)
        for iface in SNAP_INTERFACES:
            self.run_in_vm_and_check(f"sudo snap connect microceph:{iface}", 30, vm_name=vm_name)

    def bootstrap_microceph_cluster(self, mon_ip=""):
        """Runs microceph cluster bootstrap and waits 30 s for stabilisation."""
        logger.console("[bootstrap] Bootstrapping MicroCeph cluster...")
        # Wait for the snap daemon to open the control socket before bootstrapping.
        # The original FOR loop falls through after 24 tries without failing, so
        # raise_on_timeout=False: on exhaustion we proceed to bootstrap anyway.
        socket_wait = [0]

        def log_socket_wait():
            socket_wait[0] += 1
            logger.console(f"[bootstrap] Waiting for MicroCeph control socket ({socket_wait[0]})...")

        self._poll_until(
            lambda: self.run_in_vm(f"test -S {MICROCEPH_CONTROL_SOCKET}", 15).rc == 0,
            attempts=24,
            interval=5,
            fail_msg="",
            raise_on_timeout=False,
            between=log_socket_wait,
        )
        if mon_ip != "":
            self.run_in_vm_and_check(f"sudo microceph cluster bootstrap --mon-ip {mon_ip}", 120)
        else:
            self.run_in_vm_and_check("sudo microceph cluster bootstrap", 120)
        self.run_in_vm_and_check("sudo microceph.ceph version", 30)
        self.run_in_vm_and_check("sudo microceph.ceph status", 30)
        time.sleep(30)
        self.run_in_vm_and_check("sudo microceph.ceph status", 30)
        self.run_in_vm_and_check("sudo microceph.ceph health", 30)

    # -----------------------------------------------------------------------
    # OSD / disk operations (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def add_encrypted_osds(self):
        """Enables dm-crypt, creates loop devices, adds two encrypted OSDs."""
        logger.console("[osd] Adding encrypted OSDs with dm-crypt...")
        self.run_in_vm_and_check("sudo snap connect microceph:dm-crypt", 30)
        self.run_in_vm_and_check("sudo snap restart microceph.daemon", 60)
        self.create_loop_devices()
        self.run_in_vm_and_check("sudo microceph disk add /dev/sdia /dev/sdib --wipe --encrypt", 120)
        time.sleep(30)
        out = self.run_in_vm("sudo microceph disk list --json", 30).stdout
        count = self._count_configured_disks(out, "/dev/sdia", "/dev/sdib")
        if count != 2:
            raise AssertionError(f"Expected 2 encrypted disks, got {count}")

    def add_lvm_volume_osd(self):
        """Creates an LVM volume on a loop device and adds it as an OSD."""
        logger.console("[osd] Adding LVM volume OSD...")
        lf = self.run_in_vm("mktemp /tmp/mctestXXXXXX", 30).stdout.strip()
        self.run_in_vm_and_check(f"sudo truncate -s 4G {lf}", 30)
        ld = self.run_in_vm(f"sudo losetup --show -f {lf}", 30).stdout.strip()
        self.run_in_vm_and_check(f"sudo pvcreate {ld}", 30)
        self.run_in_vm_and_check(f"sudo vgcreate vgtst {ld}", 30)
        self.run_in_vm_and_check("sudo lvcreate -l100%FREE --name lvtest vgtst", 30)
        self.run_in_vm_and_check("sudo microceph disk add /dev/vgtst/lvtest --wipe", 120)
        time.sleep(20)
        self.run_in_vm_and_check("sudo microceph.ceph -s", 30)
        count = self._count_configured_disks(
            self.run_in_vm("sudo microceph disk list --json", 30).stdout, "/dev/vgtst/lvtest"
        )
        if count != 1:
            raise AssertionError("LVM OSD not found in disk list")

    def create_loop_device_at(self, device, size="4G"):
        """Creates a single named loop-backed block device at *device* on the outer VM."""
        lf = self.run_in_vm("mktemp /tmp/mctestXXXXXX", 30).stdout.strip()
        self.run_in_vm_and_check(f"sudo truncate -s {size} {lf}", 30)
        ld = self.run_in_vm(f"sudo losetup --show -f {lf}", 30).stdout.strip()
        minor = ld.replace("/dev/loop", "")
        self.run_in_vm_and_check(f"sudo mknod -m 0660 {device} b 7 {minor}", 30)

    def create_loop_devices(self):
        """Creates /dev/sdia, /dev/sdib, /dev/sdic as loop-backed devices."""
        logger.console("[osd] Creating loop devices /dev/sdia, /dev/sdib, /dev/sdic...")
        for l in DEFAULT_LOOP_SUFFIXES:
            self.create_loop_device_at(f"{LOOP_DEV_PREFIX}{l}")

    # -----------------------------------------------------------------------
    # Multi-node LXD container setup (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def setup_lxd_in_vm(self):
        """Installs and initialises LXD inside the outer VM."""
        logger.console(f"[setup] Setting up LXD inside {self._outer_vm()} (may take several minutes)...")
        # snap install and snap refresh below both need the Snap Store.
        self.probe_instance_network()
        check = self.run_in_vm('sudo snap list | grep -cF "lxd" || true', 30)
        if check.stdout.strip() != "1":
            self.run_in_vm_with_snap_retry("sudo snap install lxd", 300)
        self.run_in_vm_with_snap_retry("sudo snap refresh", 300)
        self.run_in_vm_and_check("sudo snap set lxd daemon.group=adm", 30)
        # Force a btrfs (copy-on-write) storage pool. On the default "dir" backend every
        # lxc init / publish is a full rootfs copy, which serializes ~6 x 1.5GB copies in
        # multi-node setup; btrfs makes instance creation a near-instant reflink snapshot.
        # Size the loop file explicitly: the auto default (~20% of free space, capped at
        # 30GB) can be too small for the base image + 4 node rootfs deltas + loop OSDs
        # that replication suites create inside container rootfs.
        loop_size = BuiltIn().get_variable_value("${LXD_STORAGE_LOOP_SIZE}", 25)
        self.run_in_vm_and_check(
            f"sudo lxd init --auto --storage-backend btrfs --storage-create-loop {loop_size}", 60
        )

    def build_base_lxd_image(self, home):
        """Builds the ubuntu-22.04-microceph base LXD image with tools and MicroCeph pre-installed."""
        logger.console("[setup] Building base LXD image with tools and MicroCeph...")
        # Namespaced builder instance plus up-front best-effort cleanup (rc ignored).
        builder = IMG_BUILDER_NAME
        self.run_in_vm(f"lxc delete --force {builder}", 30)
        self.run_in_vm(f"lxc image delete {MICROCEPH_IMAGE_ALIAS}", 30)
        self.run_in_vm_and_check(f"lxc init local:{BASE_IMAGE_ALIAS} {builder}", 120)
        self.run_in_vm_and_check(f"lxc config set {builder} security.privileged true", 10)
        self.run_in_vm_and_check(f"lxc config set {builder} security.nesting true", 10)
        # run_in_vm already wraps the command in `bash -eo pipefail -c`, so the
        # original's redundant outer `bash -c "..."` wrapper is dropped and the
        # printf|lxc pipeline is passed directly. RAW_LXC_DEVICE_ALLOW carries the
        # literal backslash-n the remote printf needs.
        self.run_in_vm_and_check(
            f"printf '{RAW_LXC_DEVICE_ALLOW}' | lxc config set {IMG_BUILDER_NAME} raw.lxc -",
            10,
        )
        self.run_in_vm_and_check(f"lxc config device add {builder} homedir disk source={home} path=/mnt", 10)
        self.run_in_vm_and_check(f"lxc start {builder}", 60)
        time.sleep(5)
        # snap-version readiness loop: break as soon as `snap version` succeeds.
        # raise_on_timeout=False mirrors the original break-and-fall-through: if snap never
        # reports ready we proceed anyway and the apt/snap calls below surface any real problem.
        self._poll_until(
            lambda: self.exec_in_container(builder, "snap", "version", timeout=10).rc == 0,
            attempts=20,
            interval=3,
            fail_msg="",
            raise_on_timeout=False,
        )
        self.probe_instance_network(builder)
        # Two calls rather than one chained string, so a stalled install is retried
        # without repeating the update, and each gets its own attempt budget.
        self.apt_update(builder)
        self.apt_install(VM_APT_TOOLS, builder)
        self.prepare_snapd_for_local_snap(builder)
        self.run_in_container_with_snap_retry(
            builder, f"snap install --dangerous {MNT_SNAP_GLOB}", 600
        )
        connects = " && ".join(f"snap connect microceph:{iface}" for iface in SNAP_INTERFACES_MINIMAL)
        self.run_in_container_and_check(builder, connects, 120)
        self.exec_in_container(builder, "snap", "alias", "microceph.ceph", "ceph", timeout=30, check=True)
        # The remote sed command must contain a SINGLE literal backslash before each '*'
        # (matching the original .resource cell '\\*\\*', which Robot unescapes to '\*\*').
        # In this Python string each '\\' is one literal backslash, so '\\*\\*' -> '\*\*'.
        self.run_in_container_and_check(
            builder,
            f"sed -e 's|/sys/devices/\\*\\*/ r,|/sys/devices/** r,|' -i.bak {SNAP_APPARMOR_PROFILE}",
            30,
        )
        self.run_in_vm_and_check(f"lxc stop {builder}", 60)
        self.run_in_vm_and_check(f"lxc publish {builder} --alias {MICROCEPH_IMAGE_ALIAS}", 300)
        self.run_in_vm_and_check(f"lxc delete {builder}", 10)
        logger.console("[setup] Base image ubuntu-22.04-microceph ready.")

    def create_lxd_containers_with_loop_devices(self, network_type="public"):
        """Creates 4 privileged LXD containers with loop-back disks."""
        logger.console(f"[setup] Creating LXD containers with loop devices (network={network_type})...")
        self.run_in_vm_and_check(f"lxc network create {network_type}", 60)
        nw = self._network_cidr(network_type)
        gw = nw.split("/")[0]
        mask = nw.split("/")[1]
        home = self.run_in_vm("echo $HOME", 10).stdout.strip()
        inner_image = BuiltIn().get_variable_value("${INNER_NODE_IMAGE}", "ubuntu:22.04")
        self.run_in_vm_and_check(f"lxc image copy {inner_image} local: --alias {BASE_IMAGE_ALIAS}", 600)
        self.build_base_lxd_image(home)
        for i, c in enumerate(NODES):
            self.run_in_vm_and_check(f"lxc init local:{MICROCEPH_IMAGE_ALIAS} {c}", 120)
            self.run_in_vm_and_check(f"lxc config set {c} security.privileged true", 10)
            self.run_in_vm_and_check(f"lxc config set {c} security.nesting true", 10)
            self.run_in_vm_and_check(
                f"printf '{RAW_LXC_DEVICE_ALLOW}' | lxc config set {c} raw.lxc -",
                10,
            )
            self.run_in_vm_and_check(f"lxc config device add {c} homedir disk source={home} path=/mnt", 10)
            self.run_in_vm_and_check(f"lxc network attach {network_type} {c} eth2", 10)
            self.run_in_vm_and_check(f"lxc start {c}", 60)
            time.sleep(2)
            dev = self._last_eth_interface(
                self.run_in_container_unchecked(c, "ip a", 30).stdout
            )
            self.exec_in_container(c, "ip", "addr", "add", f"{gw}{i}/{mask}", "dev", dev, timeout=10, check=True)
            lf = self.run_in_vm(f"sudo mktemp -p /mnt mctest-{i}-XXXX.img", 30).stdout.strip()
            self.run_in_vm_and_check(f"sudo truncate -s 1G {lf}", 30)
            ld = self.run_in_vm(f"sudo losetup --show -f {lf}", 30).stdout.strip()
            minor = ld.replace("/dev/loop", "")
            self.exec_in_container(c, "mknod", "-m", "0660", "/dev/sdia", "b", "7", minor, timeout=10, check=True)
            self.exec_in_container(c, "ln", "-s", "/bin/true", "/usr/local/bin/udevadm", timeout=10, check=True)
        self.install_tools()

    def install_microceph_on_all_nodes(self, snap_path=None):
        """Activates the pre-baked local snap on all 4 inner containers."""
        snap_path = snap_path or self._snap_path()
        if not snap_path:
            logger.warn("SNAP_PATH not set - skipping multi-node snap installation")
            return
        logger.console("[install] Activating MicroCeph on all nodes...")
        for container in NODES:
            logger.console(f"[install] Activating on {container}...")
            self.ensure_snap_mount_healthy(container)
            self.exec_in_container(container, "apparmor_parser", "-r", SNAP_APPARMOR_PROFILE, timeout=60, check=True)
            self.exec_in_container(container, "snap", "restart", "microceph.daemon", timeout=120, check=True)

    def install_microceph_from_store_on_all_nodes(self, channel):
        """Installs microceph from the Snap Store *channel* on all 4 inner containers."""
        logger.console(f"[install] Installing MicroCeph from store ({channel}) on all nodes...")
        for container in NODES:
            self.ensure_snap_mount_healthy(container)
            # Separate calls rather than one chained string, so the store install can be
            # retried without re-running the purge and the apt-get, and a stalled apt-get
            # install without repeating the update. The purge is local and needs no
            # network budget; the apt-get calls get the same ceilings as install_tools().
            self.run_in_container_and_check(
                container, "sudo snap remove --purge microceph >/dev/null 2>&1 || true", 60
            )
            # Store install needs only s3cmd (not jq), so the apt-get install list is
            # kept literal rather than driven from VM_APT_TOOLS.
            self.apt_update(container)
            self.apt_install(["s3cmd"], container)
            self.run_in_container_with_snap_retry(
                container, f"sudo snap install microceph --channel {channel}", 600
            )

    def bootstrap_head_node(self, network_mode="public", extra_flags=""):
        """Bootstraps microceph on node-wrk0."""
        head = HEAD_NODE
        logger.console(f"[cluster] Bootstrapping head node ({head}, network={network_mode})...")
        if network_mode == "public":
            nw = self._network_cidr("public")
            self.run_in_container(
                head, f"microceph cluster bootstrap --public-network={nw} {extra_flags}", 120
            )
            time.sleep(5)
            nw = self._network_cidr("public")
            gw = nw.split("/")[0]
            node_ip = f"{gw}0"
            cnt = self.run_in_container_unchecked(
                head,
                f"grep 'mon host' {CEPH_CONF} | grep -c '{node_ip}'",
                30,
            ).stdout.strip()
            if cnt != "1":
                raise AssertionError(
                    f"IP {node_ip} not exactly-once on mon host line in {head} ceph.conf (mirrors verify_bootstrap_configs)"
                )
            pub_count = self.run_in_container_unchecked(
                head,
                f"grep -c 'public_network = {nw}' {CEPH_CONF}",
                30,
            ).stdout.strip()
            if pub_count != "1":
                raise AssertionError(
                    f"public_network = {nw} not exactly-once in {head} ceph.conf (mirrors verify_bootstrap_configs)"
                )
        elif network_mode == "internal":
            nw = self._network_cidr("internal")
            gw = nw.split("/")[0]
            node_ip = f"{gw}0"
            self.run_in_container(
                head, f"microceph cluster bootstrap --microceph-ip={node_ip} {extra_flags}", 120
            )
            time.sleep(10)
            self.run_in_container(head, f"microceph status | grep {head} | grep {node_ip}", 30)
        else:
            self.run_in_container(head, f"microceph cluster bootstrap {extra_flags}", 120)
        self.run_in_container(head, "microceph status", 30)
        time.sleep(4)
        self.run_in_container(
            head, f'microceph.ceph -s | grep "mon: 1 daemons, quorum {head}"', 30
        )

    def bootstrap_multi_subnet_head(self):
        """Bootstraps node-wrk0 across two subnets, mon-ip on the SECOND listed one.

        Reproduces canonical/microceph#734: the head already has an address on the
        "public" network (eth2, from create_lxd_containers_with_loop_devices). This
        creates a second LXD network ("subnetb"), attaches it as an extra NIC,
        assigns the head an address on it, and bootstraps with a comma-delimited
        --public-network / --cluster-network plus --mon-ip set to the address on the
        SECOND listed subnet -- the exact case that failed before multi-subnet
        support. Returns [public_networks, mon_ip] for the suite to assert against.
        """
        head = HEAD_NODE
        logger.console("[cluster] Bootstrapping head node across two subnets...")
        self.run_in_vm_and_check("lxc network create subnetb", 60)
        public_cidr = self._network_cidr("public")
        second_cidr = self._network_cidr("subnetb")
        _, mask2 = second_cidr.split("/")
        mon_ip = self._host_address(second_cidr, 10)
        self.run_in_vm_and_check(f"lxc network attach subnetb {head} eth3", 10)
        time.sleep(2)
        dev = self._last_eth_interface(
            self.run_in_container_unchecked(head, "ip a", 30).stdout
        )
        self.exec_in_container(
            head, "ip", "addr", "add", f"{mon_ip}/{mask2}", "dev", dev, timeout=10, check=True
        )
        public_networks = f"{public_cidr},{second_cidr}"
        self.run_in_container(
            head,
            f"microceph cluster bootstrap --public-network={public_networks} "
            f"--cluster-network={public_networks} --mon-ip={mon_ip}",
            120,
        )
        time.sleep(5)
        self.run_in_container(head, "microceph status", 30)
        return [public_networks, mon_ip]

    def join_worker_nodes_to_cluster(self, network_mode="public"):
        """Joins node-wrk1..3 to the cluster."""
        logger.console(f"[cluster] Joining worker nodes to cluster ({network_mode})...")
        head = HEAD_NODE
        nw = self._network_cidr(network_mode)
        gw, mask = nw.split("/")
        mon_ips = [f"{gw}0"]
        for i in range(1, len(NODES)):
            node = NODES[i]
            logger.console(f"[cluster] Joining {node}...")
            tok = self.exec_in_container(head, "microceph", "cluster", "add", node, timeout=60).stdout.strip()
            if network_mode == "internal":
                node_ip = f"{gw}{i}"
                self.run_in_container(
                    node, f"microceph cluster join {tok} --microceph-ip={node_ip}", 120
                )
                time.sleep(10)
                self.run_in_container(
                    head, f"microceph status | grep {node} | grep {node_ip}", 30
                )
            else:
                self.run_in_container(node, f"microceph cluster join {tok}", 120)
            if network_mode == "public":
                for ip in mon_ips:
                    ip_count = self.run_in_container_unchecked(
                        node,
                        f"grep 'mon host' {CEPH_CONF} | grep -c '{ip}'",
                        30,
                    ).stdout.strip()
                    if ip_count != "1":
                        raise AssertionError(
                            f"IP {ip} not exactly-once on mon host line of {node} (mirrors verify_bootstrap_configs)"
                        )
                pub_count = self.run_in_container_unchecked(
                    node,
                    f"grep -c 'public_network = {nw}' {CEPH_CONF}",
                    30,
                ).stdout.strip()
                if pub_count != "1":
                    raise AssertionError(
                        f"public_network = {nw} not exactly-once in {node} ceph.conf (mirrors verify_bootstrap_configs)"
                    )
                mon_ips.append(f"{gw}{i}")
        self.wait_for_n_nodes_in_cluster(len(NODES))
        self.run_in_container(head, "microceph status", 30)
        self.run_in_container(head, "microceph.ceph -s", 30)

    # -----------------------------------------------------------------------
    # Multi-node specific helpers (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def enable_services_on_node(self, node):
        """Enables mon/mds/mgr services on *node*.

        DEAD KEYWORD (pre-existing): no suite calls "Enable Services On Node"; the multi-node
        suite uses its own "Enable Services On Head Node For" (a different, node-wrk0-driven
        implementation). Ported from the pre-refactor harness as-is, except that the ceph -s
        probe decides in Python instead of piping into grep -q; flagged for a maintainer to
        confirm before removing rather than silently dropped.
        """
        logger.console(f"[cluster] Enabling mon/mds/mgr on {node}...")
        for svc in ("mon", "mds", "mgr"):
            self.run_in_vm_and_check(f"sudo microceph enable {svc} --target {node}", 120)
        for _ in range(8):
            result = self.run_in_vm("sudo microceph.ceph -s", 30, quiet=True)
            if result.rc == 0 and re.search(rf"mon: .*daemons.*{re.escape(node)}", result.stdout):
                break
            time.sleep(2)
        self.run_in_vm_and_check("sudo microceph.ceph -s", 30)

    def remove_node(self, node):
        """Removes *node* from the cluster.

        DEAD KEYWORD (pre-existing): no suite calls "Remove Node"; the multi-node suite uses its
        own "Remove Node Head Node" (node-wrk0-driven, with health-wait and retry). Ported from
        the pre-refactor harness as-is, except that the ceph -s probe decides in Python instead
        of piping into grep -q; flagged for a maintainer to confirm before removing.
        """
        logger.console(f"[cluster] Removing node {node}...")
        self.run_in_vm_and_check(f"sudo microceph cluster remove {node}", 120)
        for _ in range(8):
            result = self.run_in_vm("sudo microceph.ceph -s", 30, quiet=True)
            if result.rc != 0 or not re.search(rf"mon: .*daemons.*{re.escape(node)}", result.stdout):
                break
            time.sleep(5)
        time.sleep(1)
        self.run_in_vm_and_check("sudo microceph.ceph -s", 30)
        self.run_in_vm_and_check("sudo microceph status", 30)

    @staticmethod
    def _is_member_not_found_error(stderr):
        """Returns True when *stderr* is a 'cluster member ... not found' error.

        Matches the real `microceph cluster remove` failure text, e.g.
        'Error: ... cluster member "node-wrk3" not found'. A None or empty
        *stderr* (no error text, e.g. the command succeeded) is not a match.
        """
        if not stderr:
            return False
        return re.search(r'cluster member .* not found', stderr) is not None

    def get_node_ip(self, container):
        """Returns the primary IP of *container* (first address from hostname -I), or "" if none.

        Mirrors the pre-refactor ``hostname -I | cut -d ' ' -f1`` + ``.strip()`` which yielded
        an empty string (not an IndexError) when the network was not yet up, so the single NFS
        caller surfaces an informative mount failure rather than masking it with an IndexError.
        """
        parts = self.exec_in_container(container, "hostname", "-I", timeout=30).stdout.split()
        return parts[0] if parts else ""

    # -----------------------------------------------------------------------
    # Upgrade helpers (migrated from microceph_harness.resource)
    #
    # Note: the pre-refactor harness also defined "Refresh Multi Node Snap", which had no suite
    # caller (dead) and was intentionally not ported. Recorded here so the omission is a
    # documented decision rather than a silent drop.
    # -----------------------------------------------------------------------

    def upgrade_multi_node(self):
        """Upgrades all 4 inner containers to the local snap build."""
        logger.console("[upgrade] Upgrading all nodes to local snap build...")
        connects = " && ".join(f"snap connect microceph:{iface}" for iface in SNAP_INTERFACES_MINIMAL)
        for container in NODES:
            logger.console(f"[upgrade] Upgrading {container}...")
            self.prepare_snapd_for_local_snap(container)
            self.run_in_container_with_snap_retry(
                container, f"sudo snap install --dangerous {MNT_SNAP_GLOB}", 600
            )
            self.run_in_container_and_check(container, connects, 60)
            time.sleep(15)
            osd_up_cmd = "microceph.ceph osd status 2>/dev/null | grep -c 'exists,up' || echo 0"

            def osd_up_count():
                return self._safe_int(
                    self.run_in_container_unchecked(container, osd_up_cmd, 30).stdout.strip()
                )

            # Require exactly 3 OSDs up on TWO consecutive polls before trusting it: the
            # first "3 up" reading can land just before a transient dip in the rolling
            # restart, and a single post-loop re-query then failed the upgrade.
            consecutive = [0]
            last_count = [0]

            def three_osds_up_twice():
                last_count[0] = osd_up_count()
                consecutive[0] = self._advance_consecutive(consecutive[0], last_count[0] == 3)
                return consecutive[0] >= 2

            self._poll_until(
                three_osds_up_twice,
                # One poll more than the original 36-poll budget: the second, confirming
                # poll must not eat into it.
                attempts=37,
                interval=10,
                fail_msg=lambda: (
                    f"Expected exactly 3 OSD up on two consecutive polls after upgrading "
                    f"{container} (last count: {last_count[0]})"
                ),
            )

    @staticmethod
    def _advance_consecutive(current, ok):
        """Returns the consecutive-success count after one poll: +1 when ok, else reset to 0.

        Pure helper for the two-consecutive-polls OSD readiness gate so the
        reset-on-dip behaviour is unit-testable.
        """
        return current + 1 if ok else 0

    # -----------------------------------------------------------------------
    # Multi-site replication getters (migrated from microceph_harness.resource)
    # -----------------------------------------------------------------------

    def get_synced_image_count_on_node(self, node):
        """Returns string: total images across all RBD replication entries on *node*."""
        return str(
            rbd_synced_image_count(
                self.exec_in_container(node, "sudo", "microceph", "replication", "list", "rbd", "--json", timeout=30).stdout
            )
        )

    def get_primary_image_count_on_node(self, node):
        """Returns string: count of RBD images where is_primary==true on *node*."""
        return str(
            rbd_primary_image_count(
                self.exec_in_container(node, "sudo", "microceph", "replication", "list", "rbd", "--json", timeout=30).stdout
            )
        )

    def get_rbd_mirror_pool_health(self, node, pool):
        """Returns the summary health string (OK/WARNING/ERROR/UNKNOWN) for *pool* on *node*."""
        return rbd_mirror_health(
            self.exec_in_container(
                node, "sudo", "microceph.rbd", "mirror", "pool", "status", pool, "--verbose", timeout=30
            ).stdout
        )

    @staticmethod
    def _is_cluster_export_deadline(stderr):
        """Returns True when *stderr* is the control-socket deadline of `microceph cluster export` (pure helper).

        Observed as 'Error: failed to fetch cluster state: Get "http://control.socket/1.0/cluster":
        context deadline exceeded'. Both parts must be present, so no other timeout is retried.
        """
        text = stderr or ""
        return "http://control.socket" in text and "context deadline exceeded" in text

    def export_cluster_token(self, node, remote_name, attempts=10, interval=3):
        """Returns a cluster export token, retrying only the control-socket deadline.

        Snaps with the 5 s client deadline abandon a slow export with 'context deadline exceeded'.
        The export is idempotent, so it is attempted up to *attempts* times, *interval* seconds
        apart, and each retry is announced on the console. Any other failure, including the 60 s
        exec timeout and an exit 0 without a token, raises at once. The command is echoed once;
        the probes are quiet, so only retries are announced.
        """
        attempts = int(attempts)
        token = [""]
        last_error = [""]
        attempt = [0]

        def error_message(reason):
            return f"failed to export cluster token for {remote_name} on {node}; last error: {reason}"

        def predicate():
            attempt[0] += 1
            result = self.exec_in_container(
                node,
                "microceph",
                "cluster",
                "export",
                remote_name,
                timeout=60,
                quiet=True,
            )
            token[0] = result.stdout.strip()
            last_error[0] = result.stderr.strip()
            if result.rc != 0:
                if self._is_cluster_export_deadline(result.stderr):
                    return False
                raise AssertionError(error_message(last_error[0] or f"exit code {result.rc}"))
            if token[0] == "":
                raise AssertionError(error_message("empty token"))
            return True

        def announce():
            if attempt[0] < attempts:
                logger.console(
                    f"[replication] transient cluster export error ({remote_name} on {node}), "
                    f"attempt {attempt[0]}/{attempts}: {self._last_line(last_error[0])}; retrying..."
                )

        self._echo_cmd(f"[{node}] microceph cluster export {remote_name}", quiet=False)
        self._poll_until(
            predicate,
            attempts=attempts,
            interval=interval,
            fail_msg=lambda: error_message(last_error[0]),
            between=announce,
        )
        return token[0]

    def assert_remote_list_has(self, node, field, value):
        """Asserts microceph remote list on *node* has an entry whose *field* == *value*.

        Mirrors ``lxc exec <node> -- microceph remote list --json | jq -e 'any(.[]; .<field> ==
        "<value>")'``: fetches the raw JSON through the container-exec helper and decides in
        Python (no jq), raising AssertionError when no matching remote is present.
        """
        out = self.exec_in_container(node, "microceph", "remote", "list", "--json", timeout=30).stdout
        if not self._remote_list_has(out, field, value):
            raise AssertionError(f"remote list on {node} has no entry with {field}={value}")

    # -----------------------------------------------------------------------
    # Deferred-Ceph / role-managed placement keywords
    #
    # Keywords fetch raw JSON from the MicroCeph control socket (minimum
    # remote I/O) and decide locally via the pure parsers in
    # placement_status.py (unit-tested in test_harness_helpers.py).
    # -----------------------------------------------------------------------

    def microceph_api_get(self, path):
        """GETs a path from the MicroCeph control socket on the outer VM (single-node)
        and returns the raw JSON stdout."""
        res = self.run_in_vm_and_check(
            f"sudo curl -s --unix-socket {MICROCEPH_CONTROL_SOCKET} http://localhost/1.0/{path}", 30
        )
        return res.stdout

    def microceph_api_put(self, path, body, timeout=120):
        """PUTs a JSON body to a path on the MicroCeph control socket on the outer VM.

        Returns the raw response body; decide on it with `Response Status Code`.
        """
        res = self.run_in_vm_and_check(
            f"sudo curl -s -X PUT --unix-socket {MICROCEPH_CONTROL_SOCKET}"
            f" -H 'Content-Type: application/json' -d '{body}' http://localhost/1.0/{path}",
            float(timeout),
        )
        return res.stdout

    def microceph_api_get_in_container(self, container, path):
        """GETs a path from the MicroCeph control socket inside an inner container."""
        res = self.exec_in_container(
            container, "curl", "-s", "--unix-socket", MICROCEPH_CONTROL_SOCKET,
            f"http://localhost/1.0/{path}", timeout=30, check=True,
        )
        return res.stdout

    def microceph_api_put_in_container(self, container, path, body, query="", timeout=300):
        """PUTs a JSON body to a path on the MicroCeph control socket inside an inner container.

        Returns the raw response body, which embeds the outcome ("status_code" 200 on
        success, "error_code" on failure); decide on it with `Response Status Code`.
        The default timeout is 300s because placement PUTs with pending removals poll
        Ceph readiness (MON quorum, MGR, MDS) which can take minutes. The body goes
        through the argv-based container exec helper, so no shell ever interprets it.
        """
        res = self.exec_in_container(
            container, "curl", "-s", "-X", "PUT", "--unix-socket", MICROCEPH_CONTROL_SOCKET,
            "-H", "Content-Type: application/json", "-d", body,
            f"http://localhost/1.0/{path}{query}", timeout=float(timeout), check=True,
        )
        return res.stdout

    def microceph_api_delete_in_container(self, container, path):
        """DELETEs a path on the MicroCeph control socket inside an inner container.

        Returns the raw response body JSON.
        """
        res = self.exec_in_container(
            container, "curl", "-s", "-X", "DELETE", "--unix-socket", MICROCEPH_CONTROL_SOCKET,
            f"http://localhost/1.0/{path}", timeout=60, check=True,
        )
        return res.stdout

    # -----------------------------------------------------------------------
    # Placement API on named guest VMs (multi-VM RGW placement suite)
    #
    # These mirror the container variants but run curl inside a sibling LXD
    # VM, so a policy can be submitted from a non-head member over that
    # member's own control socket. Bodies without TLS material go inline;
    # material-bearing policies are built from files inside the VM (see
    # write_rgw_tls_policy_in_vm) and submitted with -d @file so no secret
    # value ever appears in a command line, the journal, or the Robot log.
    # -----------------------------------------------------------------------

    def microceph_api_get_in_vm(self, vm_name, path):
        """GETs a path from the MicroCeph control socket inside a named guest VM."""
        res = self.run_in_vm_and_check(
            f"sudo curl -s --unix-socket {MICROCEPH_CONTROL_SOCKET} http://localhost/1.0/{path}",
            30, vm_name=vm_name,
        )
        return res.stdout

    def microceph_api_put_in_vm(self, vm_name, path, body, timeout=300):
        """PUTs a JSON body to a path on the control socket inside a named guest VM.

        Returns the raw response body; decide on it with `Response Status Code`.
        """
        res = self.run_in_vm_and_check(
            f"sudo curl -s -X PUT --unix-socket {MICROCEPH_CONTROL_SOCKET}"
            f" -H 'Content-Type: application/json' -d '{body}' http://localhost/1.0/{path}",
            float(timeout), vm_name=vm_name,
        )
        return res.stdout

    def microceph_api_delete_in_vm(self, vm_name, path, timeout=60):
        """DELETEs a path on the control socket inside a named guest VM."""
        res = self.run_in_vm_and_check(
            f"sudo curl -s -X DELETE --unix-socket {MICROCEPH_CONTROL_SOCKET} http://localhost/1.0/{path}",
            float(timeout), vm_name=vm_name,
        )
        return res.stdout

    def get_placement_status_json_in_vm(self, vm_name):
        """Returns the placement status JSON from a named guest VM."""
        return self.microceph_api_get_in_vm(vm_name, "placement")

    def microceph_api_delete(self, path, vm_name=None, timeout=60):
        """DELETEs a path on the control socket on the outer VM (or vm_name)."""
        res = self.run_in_vm_and_check(
            f"sudo curl -s -X DELETE --unix-socket {MICROCEPH_CONTROL_SOCKET} http://localhost/1.0/{path}",
            float(timeout), vm_name=vm_name,
        )
        return res.stdout

    def microceph_api_put_from_file_in_vm(self, path, body_file, timeout=300, vm_name=None):
        """PUTs a pre-built JSON body file to a path on the control socket.

        -d @file keeps the body out of every command line; sudo's journal
        entry would carry only the file path, so the TLS-bearing policies
        submitted this way cannot leak through the audit log either.
        """
        res = self.run_in_vm_and_check(
            f"sudo curl -s -X PUT --unix-socket {MICROCEPH_CONTROL_SOCKET}"
            f" -H 'Content-Type: application/json' -d @{body_file} http://localhost/1.0/{path}",
            float(timeout), vm_name=vm_name,
        )
        return res.stdout

    def wait_for_cluster_members_in_vm(self, *members, tries=30, vm_name=None):
        """Polls `microceph status` inside *vm_name* until every name in *members* appears."""
        members = list(members)

        def predicate():
            out = self.run_in_vm("sudo microceph status", 30, quiet=True, vm_name=vm_name).stdout
            present = placement_status.cluster_member_names(out)
            return all(m in present for m in members)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=f"not all cluster members visible: {', '.join(members)}",
        )

    def wait_for_cluster_health_ok_in_vm(self, tries=100, interval=3, vm_name=None, ignore_checks=None):
        """Polls microceph.ceph health inside *vm_name* until HEALTH_OK.

        *ignore_checks* names health checks (a comma-separated string from Robot,
        or any iterable of names) that may remain at HEALTH_WARN without failing
        the wait. On timeout the failure message carries the last health output
        and ``ceph health detail`` is logged.
        """
        vm = vm_name or self._outer_vm()
        if ignore_checks is None:
            ignored = frozenset()
        elif isinstance(ignore_checks, str):
            ignored = frozenset(name.strip() for name in ignore_checks.split(",") if name.strip())
        else:
            ignored = frozenset(ignore_checks)
        last_health = [""]

        def predicate():
            res = self.run_in_vm("sudo microceph.ceph health -f json", 30, quiet=True, vm_name=vm)
            last_health[0] = res.stdout.strip()
            return res.rc == 0 and self._health_is_ok_ignoring(last_health[0], ignored)

        def on_fail():
            self.run_in_vm("sudo microceph.ceph health detail", 30, vm_name=vm)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=interval,
            fail_msg=lambda: f"cluster never reached HEALTH_OK on {vm} (last: {last_health[0] or 'no output'})",
            on_fail=on_fail,
        )

    def wait_for_osd_count_in_vm(self, expect, tries=20, vm_name=None):
        """Polls ceph -s -f json inside *vm_name* until num_in_osds >= *expect*."""
        def predicate():
            out = self.run_in_vm(
                "sudo microceph.ceph -s -f json 2>/dev/null", 30, quiet=True, vm_name=vm_name
            ).stdout
            _, num_in = self._ceph_osd_counts(out)
            return num_in >= int(expect)

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=f"never reached {expect} OSD(s) on {vm_name or self._outer_vm()}",
        )

    def mon_count_in_vm(self, vm_name=None):
        """Returns the monmap daemon count from ceph -s -f json inside *vm_name* (0 on failure)."""
        res = self.run_in_vm("sudo microceph.ceph -s -f json 2>/dev/null", 30, quiet=True, vm_name=vm_name)
        if res.rc != 0:
            return 0
        return placement_status.mon_count(res.stdout)

    def response_status_code(self, raw):
        """Returns the code embedded in a microcluster API response body (int).

        200 for a sync success, the error_code (e.g. 400) for an error body, 0
        for unparseable bodies (so comparisons against 200 fail closed).
        """
        return placement_status.response_code(raw)

    def get_capabilities_json(self):
        """Returns the capabilities JSON from the outer VM snap."""
        return self.microceph_api_get("cluster/capabilities")

    def get_supported_capabilities(self):
        """Returns the list of deferred-Ceph / placement capability markers advertised by the outer VM snap."""
        return placement_status.supported_capabilities(self.get_capabilities_json())

    def get_placement_status_json(self):
        """Returns the placement status JSON from the outer VM snap."""
        return self.microceph_api_get("placement")

    def get_placement_status_json_in_container(self, container):
        """Returns the placement status JSON from an inner container."""
        return self.microceph_api_get_in_container(container, "placement")

    def placement_policy_active(self):
        """Returns True when the outer VM snap reports an active placement policy."""
        return placement_status.placement_active(self.get_placement_status_json())

    def assert_lifecycle_state(self, expected_state, container=""):
        """Asserts the ceph bootstrap lifecycle state in the placement status JSON.

        Runs on the outer VM by default; pass container= to assert inside an
        inner container.
        """
        if container == "":
            raw = self.get_placement_status_json()
            where = "outer VM"
        else:
            raw = self.get_placement_status_json_in_container(container)
            where = container
        state = placement_status.bootstrap_state(raw)
        if state != expected_state:
            raise AssertionError(
                f"Expected bootstrap_state={expected_state} on {where}, got {state or '<absent>'}: {raw}"
            )

    def assert_bootstrap_state_in_container(self, container, expected_state):
        """Asserts the lifecycle bootstrap_state in the placement status JSON on a container."""
        self.assert_lifecycle_state(expected_state, container)

    def wait_for_microceph_control_socket(self, tries=24, vm_name=None):
        """Polls until the microceph control socket exists in the outer VM (or vm_name)."""
        self._poll_until(
            lambda: self.run_in_vm(f"test -S {MICROCEPH_CONTROL_SOCKET}", 15, vm_name=vm_name).rc == 0,
            attempts=tries,
            interval=5,
            fail_msg=f"MicroCeph control socket never appeared on {vm_name or self._outer_vm()}",
        )

    def wait_for_microceph_ready_in_vm(self, vm_name, tries=24):
        """Polls `microceph status` inside *vm_name* until it exits 0.

        The control socket file survives a guest VM stop/start, so after
        restarting a stopped member this proves the daemon is actually
        answering again, not just that a stale socket file exists.
        """
        self._poll_until(
            lambda: self.run_in_vm("sudo microceph status >/dev/null", 30, quiet=True, vm_name=vm_name).rc == 0,
            attempts=tries,
            interval=5,
            fail_msg=f"microceph daemon in {vm_name} never became responsive",
        )

    def wait_for_ceph_healthy_on_container(self, container, tries=40):
        """Polls ceph health on *container* until it reports non-empty health
        that is not HEALTH_ERR."""
        logger.console(f"[health] Waiting for Ceph on {container}...")

        def predicate():
            res = self.exec_in_container(container, "microceph.ceph", "health", timeout=30)
            health = res.stdout.strip() if res.rc == 0 else ""
            if health and health != "HEALTH_ERR":
                logger.console(f"[health] Ceph health on {container}: {health}")
                return True
            return False

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=f"Ceph never came up on {container}",
        )

    def get_mon_count(self, head_node=HEAD_NODE):
        """Returns the current monmap daemon count reported by ceph -s on *head_node*.

        Returns 0 when the cluster is unreachable, so callers polling for a
        count treat an unready cluster as zero mons.
        """
        res = self.exec_in_container(head_node, "microceph.ceph", "-s", "-f", "json", timeout=30)
        if res.rc != 0:
            return 0
        return placement_status.mon_count(res.stdout)

    def wait_for_mon_count(self, n, tries=30):
        """Polls ceph -s on the head node until at least *n* mon daemons are reported."""

        def predicate():
            count = self.get_mon_count()
            if count >= int(n):
                logger.console(f"[deferred-ceph] {count} mon daemons up")
                return True
            return False

        self._poll_until(
            predicate,
            attempts=tries,
            interval=5,
            fail_msg=f"Never reached {n} mon daemons",
        )

    def assert_mon_quorum_members(self, *expected_members):
        """Assert that the Ceph MON quorum contains exactly *expected_members*."""
        res = self.exec_in_container(
            HEAD_NODE, "microceph.ceph", "quorum_status", "-f", "json", timeout=30
        )
        if res.rc != 0:
            raise AssertionError(
                f"Unable to read MON quorum (rc={res.rc}): {res.stderr or res.stdout}"
            )
        actual = sorted(placement_status.mon_quorum_names(res.stdout))
        expected = sorted(str(name) for name in expected_members)
        if actual != expected:
            raise AssertionError(
                f"Expected MON quorum {expected}, got {actual}. quorum_status: {res.stdout}"
            )

    def _observe_control_services(self, member):
        """Return the explicit MON/MGR/MDS presence dict for *member* from Ceph.

        Raises AssertionError if any of the three Ceph queries fail, so callers
        can distinguish an unreadable cluster from a genuine presence result.
        """
        commands = {
            "mon": ("quorum_status", "-f", "json"),
            "mgr": ("mgr", "metadata", "-f", "json"),
            "mds": ("mds", "stat", "-f", "json"),
        }
        results = {
            service: self.exec_in_container(HEAD_NODE, "microceph.ceph", *args, timeout=30)
            for service, args in commands.items()
        }
        failed = {
            service: result
            for service, result in results.items()
            if result.rc != 0
        }
        if failed:
            detail = "; ".join(
                f"{service}: rc={result.rc}, output={result.stderr or result.stdout}"
                for service, result in failed.items()
            )
            raise AssertionError(f"Unable to inspect control services: {detail}")

        return placement_status.control_service_presence(
            results["mon"].stdout,
            results["mgr"].stdout,
            results["mds"].stdout,
            member,
        )

    def assert_member_has_control_services(self, member, expected="yes"):
        """Assert explicit MON, MGR, and MDS presence or absence on *member*."""
        try:
            present = self._observe_control_services(member)
        except ValueError as exc:
            # Unparseable Ceph output cannot prove presence *or* absence; fail
            # rather than silently treating garbage as "service absent".
            raise AssertionError(
                f"Unable to determine control services on {member}: {exc}"
            )
        want_present = str(expected).strip().lower() == "yes"
        mismatched = [
            service for service, is_present in present.items() if is_present != want_present
        ]
        if mismatched:
            expectation = "present" if want_present else "absent"
            raise AssertionError(
                f"Expected {mismatched} to be {expectation} on {member}; observed {present}"
            )

    def wait_for_member_control_services(self, member, expected="yes", tries=24, interval=5):
        """Poll until MON, MGR, and MDS presence on *member* matches *expected*.

        Control-service teardown commits the daemon stop, map eviction, and DB
        removal, but Ceph's mgrmap/fsmap can still take a moment to converge
        (and, if an eviction is a partial no-op, up to the beacon-aging grace
        window). This poller absorbs that convergence lag so an immediately
        following absence assertion is not racy, mirroring how the add path
        polls with Wait For Mon Count. The final observed state is folded into
        the failure message on timeout.
        """
        want_present = str(expected).strip().lower() == "yes"
        expectation = "present" if want_present else "absent"
        last = {}

        def predicate():
            nonlocal last
            try:
                last = self._observe_control_services(member)
            except ValueError as exc:
                # Bad or empty Ceph output does not confirm the target state.
                # Record it and keep polling so an absence check never passes
                # on garbage; if it persists, the timeout surfaces the error.
                last = {"error": str(exc)}
                return False
            return all(is_present == want_present for is_present in last.values())

        self._poll_until(
            predicate,
            attempts=tries,
            interval=interval,
            fail_msg=lambda: (
                f"Control services on {member} never became {expectation}; "
                f"last observed {last}"
            ),
        )

    def assert_no_ceph_cluster_on_container(self, container):
        """Asserts that *container* has NOT bootstrapped Ceph: ceph status fails
        and no ceph.conf exists."""
        res = self.exec_in_container(container, "microceph.ceph", "status", timeout=30)
        if res.rc == 0:
            raise AssertionError(
                f"microceph.ceph status unexpectedly succeeded on {container}; Ceph should not be bootstrapped"
            )
        conf = self.run_in_container_unchecked(
            container, f"test -f {CEPH_CONF} && echo yes || echo no", 15
        ).stdout.strip()
        if conf != "no":
            raise AssertionError(
                f"Ceph config exists on {container} but Ceph should not be bootstrapped"
            )
