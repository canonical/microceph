package ceph

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/canonical/microceph/microceph/api/types"
	"github.com/canonical/microceph/microceph/common"
	"github.com/canonical/microceph/microceph/constants"
	"github.com/canonical/microceph/microceph/interfaces"
	"github.com/canonical/microceph/microceph/logger"
)

var (
	startRGWFunc         = startRGW
	restartRGWFunc       = restartRGW
	stopRGWFunc          = stopRGW
	checkRGWActiveFunc   = checkRGWActive
	checkRGWReadyFunc    = checkRGWReady
	checkRGWFrontendFunc = checkRGWFrontend
	createRGWKeyringFunc = createRGWKeyring
	getConfigDbFunc      = GetConfigDb
)

var errRGWInactive = errors.New("rgw service is not active")

// A first start creates the gateway's pools before it listens, so readiness
// waits far longer than a restart of an already-initialised gateway needs.
var rgwReadyTimeout = 2 * time.Minute

func rgwConfPath() string {
	return filepath.Join(constants.GetPathConst().ConfPath, "radosgw.conf")
}

func rgwTLSRoot() string {
	return filepath.Join(constants.GetPathConst().SSLFilesPath, "rgw-tls")
}

// rgwFrontendSpec contains validated, effective settings and decoded TLS material.
// An empty bindAddr or sslBindAddr keeps the beast port or ssl_port option,
// which listens on every address; a set one renders the endpoint or
// ssl_endpoint option instead. Each listener keeps its own address, so a
// frontend line written by hand is probed where it actually listens.
type rgwFrontendSpec struct {
	bindAddr    string
	port        int
	sslBindAddr string
	sslPort     int
	ssl         bool
	certPEM     []byte
	keyPEM      []byte
}

// TLS material lives in generations: one directory per certificate and key
// pair, named by the hash of both, under rgwTLSRoot. The gateway needs the
// pair to change together, and two files rewritten in place cannot promise
// that: a crash between the writes leaves a certificate beside the wrong key.
// A generation is complete before radosgw.conf refers to it, so switching
// pairs is one line in the config, rolling back is pointing that line at the
// previous directory that is still intact, and the same pair always names the
// same directory so a repeat apply finds it already staged. A rotation lands
// in a fresh directory rather than over the files the running gateway reads,
// and old generations are removed only after the config points elsewhere.
// The digest is hex-encoded because raw bytes are not a valid path component.
func (s rgwFrontendSpec) tlsGenDir() string {
	sum := sha256.New()
	sum.Write(s.certPEM)
	sum.Write(s.keyPEM)
	return filepath.Join(rgwTLSRoot(), hex.EncodeToString(sum.Sum(nil)))
}

func rgwFrontendLine(conf []byte) string {
	for _, line := range strings.Split(string(conf), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "rgw frontends = ") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// replaceRGWFrontendLine swaps only the frontend line so newer monitor and
// run-directory lines written by other paths are kept.
func replaceRGWFrontendLine(conf []byte, frontend string) []byte {
	lines := strings.Split(string(conf), "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "rgw frontends = ") {
			lines[i] = frontend
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

func rgwConfTLSPaths(conf []byte) (string, string) {
	var certPath, keyPath string
	for _, token := range strings.Fields(rgwFrontendLine(conf)) {
		value, ok := strings.CutPrefix(token, "ssl_certificate=")
		if ok {
			certPath = value
		}
		value, ok = strings.CutPrefix(token, "ssl_private_key=")
		if ok {
			keyPath = value
		}
	}
	return certPath, keyPath
}

// Beast listens on these ports when an endpoint or ssl_endpoint option names
// an address without one.
const (
	rgwBeastDefaultPort    = 80
	rgwBeastDefaultSSLPort = 443
)

// rgwListener is one beast listener: the address it binds to ("" for every
// address) and its port.
type rgwListener struct {
	addr string
	port int
}

// parseRGWEndpoint reads an endpoint or ssl_endpoint value. Beast accepts an
// address without a port and then listens on defaultPort.
func parseRGWEndpoint(value string, defaultPort int) (rgwListener, error) {
	host, portText, err := net.SplitHostPort(value)
	if err != nil {
		// No port: a bare IPv4 address, or an IPv6 one with or without brackets.
		host = strings.TrimSuffix(strings.TrimPrefix(value, "["), "]")
		if net.ParseIP(host) == nil {
			return rgwListener{}, fmt.Errorf("%w: invalid RGW listener endpoint", ErrPlacementOperationFailed)
		}
		return rgwListener{addr: host, port: defaultPort}, nil
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return rgwListener{}, fmt.Errorf("%w: invalid RGW listener port", ErrPlacementOperationFailed)
	}
	return rgwListener{addr: host, port: port}, nil
}

// rgwConfListeners reads the plain and the TLS listener from either the
// port/ssl_port or the endpoint/ssl_endpoint form of the frontend line. When
// a line declares several listeners of one kind, the last one wins.
func rgwConfListeners(conf []byte) (rgwListener, rgwListener, error) {
	var plain, secure rgwListener
	for _, token := range strings.Fields(rgwFrontendLine(conf)) {
		name, value, found := strings.Cut(token, "=")
		if !found {
			continue
		}
		var listener rgwListener
		var err error
		switch name {
		case "port", "ssl_port":
			listener.port, err = strconv.Atoi(value)
			if err != nil {
				err = fmt.Errorf("%w: invalid RGW listener port", ErrPlacementOperationFailed)
			}
		case "endpoint":
			listener, err = parseRGWEndpoint(value, rgwBeastDefaultPort)
		case "ssl_endpoint":
			listener, err = parseRGWEndpoint(value, rgwBeastDefaultSSLPort)
		default:
			continue
		}
		if err != nil {
			return rgwListener{}, rgwListener{}, err
		}
		if name == "port" || name == "endpoint" {
			plain = listener
		} else {
			secure = listener
		}
	}
	return plain, secure, nil
}

// rgwEndpoint formats an endpoint option value, bracketing IPv6 addresses as
// beast expects. It returns "" when no bind address is set.
func rgwEndpoint(bindAddr string, port int) string {
	if bindAddr == "" {
		return ""
	}
	return net.JoinHostPort(bindAddr, strconv.Itoa(port))
}

func resolveRGWTLSReuse(conf []byte) ([]byte, []byte, error) {
	certPath, keyPath := rgwConfTLSPaths(conf)
	if certPath == "" || keyPath == "" {
		return nil, nil, fmt.Errorf("%w: TLS material must be supplied for this member", ErrPlacementOperationFailed)
	}
	cert, err := os.ReadFile(certPath)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: cannot read the local RGW certificate: %w", ErrPlacementOperationFailed, err)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: cannot read the local RGW private key: %w", ErrPlacementOperationFailed, err)
	}
	_, err = tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: the local RGW TLS pair is unusable", ErrPlacementOperationFailed)
	}
	return cert, key, nil
}

func pairOnDisk(certPath, keyPath string, certPEM, keyPEM []byte) bool {
	cert, certErr := os.ReadFile(certPath)
	key, keyErr := os.ReadFile(keyPath)
	return certErr == nil && keyErr == nil && bytes.Equal(cert, certPEM) && bytes.Equal(key, keyPEM)
}

// writeRGWFile publishes a complete file, including the directory entry, before returning.
func writeRGWFile(path string, data []byte, mode os.FileMode) error {
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err == nil {
		err = file.Chmod(mode)
	}
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	err = os.Rename(file.Name(), path)
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func stageRGWTLSGeneration(genDir string, certPEM, keyPEM []byte) error {
	err := os.MkdirAll(genDir, 0700)
	if err != nil {
		return err
	}
	err = os.Chmod(genDir, 0700)
	if err != nil {
		return err
	}
	certPath := filepath.Join(genDir, "server.crt")
	keyPath := filepath.Join(genDir, "server.key")
	if !pairOnDisk(certPath, keyPath, certPEM, keyPEM) {
		err = writeRGWFile(certPath, certPEM, 0600)
		if err != nil {
			return err
		}
		err = writeRGWFile(keyPath, keyPEM, 0600)
		if err != nil {
			return err
		}
	}
	err = os.Chmod(certPath, 0600)
	if err != nil {
		return err
	}
	return os.Chmod(keyPath, 0600)
}

// The journal contains configuration paths, not certificate or private-key bytes.
// Recovery activates the pending frontend before a new apply replaces this target.
type rgwPendingApply struct {
	PreviousConfig *string `json:"previous_config"`
	PreviousActive *bool   `json:"previously_active"`
}

// rgwPendingApplyPath is the journal's on-disk path, radosgw.conf.pending
// beside radosgw.conf itself.
func rgwPendingApplyPath() string {
	return rgwConfPath() + ".pending"
}

func readPendingApply() (*rgwPendingApply, error) {
	data, err := os.ReadFile(rgwPendingApplyPath())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pending rgwPendingApply
	err = json.Unmarshal(data, &pending)
	if err != nil || pending.PreviousConfig == nil || pending.PreviousActive == nil {
		return nil, errors.New("invalid pending RGW apply journal")
	}
	return &pending, nil
}

func writePendingApplyMarker(previous []byte, active bool) error {
	conf := string(previous)
	data, err := json.Marshal(rgwPendingApply{PreviousConfig: &conf, PreviousActive: &active})
	if err != nil {
		return err
	}
	return writeRGWFile(rgwPendingApplyPath(), data, 0600)
}

// readRGWState returns radosgw.conf (nil when RGW is not configured) and the
// marker an unfinished apply left, if any, both read under radosgwConfMu.
func readRGWState() ([]byte, *rgwPendingApply, error) {
	radosgwConfMu.Lock()
	defer radosgwConfMu.Unlock()
	current, err := os.ReadFile(rgwConfPath())
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("%w: cannot read RGW configuration: %w", ErrPlacementOperationFailed, err)
	}
	pending, err := readPendingApply()
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrPlacementOperationFailed, err)
	}
	return current, pending, nil
}

// rgwFrontendFromConfig reads the frontend we must activate, independently of
// the next request. Missing listeners or TLS material must fail closed.
func rgwFrontendFromConfig(conf []byte) (rgwFrontendSpec, error) {
	var spec rgwFrontendSpec
	if !strings.HasPrefix(rgwFrontendLine(conf), "rgw frontends = beast ") {
		return spec, errors.New("RGW configuration has no supported frontend")
	}
	plain, secure, err := rgwConfListeners(conf)
	if err != nil {
		return spec, err
	}
	port, sslPort := plain.port, secure.port
	if port < 0 || port > 65535 || sslPort < 0 || sslPort > 65535 || port == sslPort {
		return spec, errors.New("RGW configuration has invalid listener ports")
	}
	certPath, keyPath := rgwConfTLSPaths(conf)
	spec = rgwFrontendSpec{bindAddr: plain.addr, port: port, sslBindAddr: secure.addr, sslPort: sslPort, ssl: sslPort != 0}
	if !spec.ssl {
		if certPath != "" || keyPath != "" {
			return spec, errors.New("RGW TLS material has no TLS listener")
		}
		return spec, nil
	}
	spec.certPEM, spec.keyPEM, err = resolveRGWTLSReuse(conf)
	return spec, err
}

// recoverPendingRGWApply establishes the on-disk frontend as a known baseline
// before another request can replace it. The caller holds serviceStartMu.
func recoverPendingRGWApply() error {
	current, pending, err := readRGWState()
	if err != nil || pending == nil {
		return err
	}
	activeErr := checkRGWActiveFunc()
	if activeErr != nil && !errors.Is(activeErr, errRGWInactive) {
		return fmt.Errorf("%w: cannot inspect RGW service: %w", ErrPlacementOperationFailed, activeErr)
	}
	// A manual restart or an interrupted apply may already have changed the
	// service, even if this recovery fails before issuing a service command.
	rb := &rgwRollback{
		confPath: rgwConfPath(), prevConf: []byte(*pending.PreviousConfig),
		prevActive: *pending.PreviousActive, serviceChanged: true,
	}
	spec, err := rgwFrontendFromConfig(current)
	if err == nil {
		err = prepareRGWKeyring()
	}
	if err == nil {
		if activeErr == nil {
			err = restartRGWFunc()
		} else {
			err = startRGWFunc()
		}
	}
	if err == nil {
		err = checkRGWReadyFunc(spec)
	}
	if err != nil {
		return fmt.Errorf("%w: cannot recover pending RGW apply: %w", ErrPlacementOperationFailed, errors.Join(err, rb.restore()))
	}

	radosgwConfMu.Lock()
	defer radosgwConfMu.Unlock()
	// A monitor refresh may have updated the config during readiness. Rebase
	// durably before removing the journal, so even a failed removal (or crash)
	// cannot leave the old rollback target attached to the next publication.
	current, err = readRGWConf()
	if err == nil {
		err = writePendingApplyMarker(current, true)
	}
	if err == nil {
		err = removeIgnoreMissing(rgwPendingApplyPath())
	}
	if err != nil {
		return fmt.Errorf("%w: cannot finish pending RGW recovery: %w", ErrPlacementOperationFailed, err)
	}
	// Recovery confirms local service state, not a database transaction.
	// Keep generations until the requested apply finishes or rolls back.
	return nil
}

type rgwRollback struct {
	confPath        string
	prevConf        []byte
	prevActive      bool
	publishedGenDir string
	prevGenDir      string
	serviceChanged  bool
}

func (rb *rgwRollback) restore() error {
	if rb == nil {
		return nil
	}
	radosgwConfMu.Lock()
	var restoreErr error
	if len(rb.prevConf) == 0 {
		// First enable: no previous config existed, so restoring means
		// removing the file this apply just wrote.
		restoreErr = removeIgnoreMissing(rb.confPath)
	} else {
		previous := rb.prevConf
		current, err := os.ReadFile(rb.confPath)
		if err != nil && !os.IsNotExist(err) {
			restoreErr = err
		} else {
			// Keep monitor/run-directory updates made since this apply began.
			if err == nil && rgwFrontendLine(current) != "" {
				previous = replaceRGWFrontendLine(current, rgwFrontendLine(rb.prevConf))
			}
			if !bytes.Equal(previous, current) {
				restoreErr = writeRGWFile(rb.confPath, previous, 0644)
			}
		}
	}
	radosgwConfMu.Unlock()
	if restoreErr != nil {
		// The published config may still reference the new pair: do not delete it.
		return fmt.Errorf("failed to restore RGW configuration: %w", restoreErr)
	}
	if rb.serviceChanged {
		if rb.prevActive {
			spec, err := rgwFrontendFromConfig(rb.prevConf)
			if err != nil {
				return fmt.Errorf("cannot verify restored RGW frontend: %w", err)
			}
			restoreErr = restartRGWFunc()
			if restoreErr == nil {
				restoreErr = checkRGWReadyFunc(spec)
			}
		} else {
			restoreErr = stopRGWFunc()
			if restoreErr == nil {
				activeErr := checkRGWActiveFunc()
				if !errors.Is(activeErr, errRGWInactive) {
					restoreErr = errors.Join(errors.New("RGW did not become inactive"), activeErr)
				}
			}
		}
		if restoreErr != nil {
			return fmt.Errorf("failed to restore RGW service state: %w", restoreErr)
		}
	}
	// The rollback is itself the completed corrective action, so the marker
	// is cleared here rather than left for a later apply to redrive.
	restoreErr = removeIgnoreMissing(rgwPendingApplyPath())
	if restoreErr != nil {
		return restoreErr
	}
	// Delete the newly staged generation only if the restored config no
	// longer names it; an apply that never changed the pair leaves
	// publishedGenDir empty and skips this.
	if rb.publishedGenDir != "" && rb.publishedGenDir != rb.prevGenDir {
		restoreErr = os.RemoveAll(rb.publishedGenDir)
		if restoreErr != nil {
			return restoreErr
		}
	}
	// Material staged by an earlier unfinished update is unreferenced now.
	pruneRGWTLSGenerations()
	return nil
}

func readRGWConf() ([]byte, error) {
	conf, err := os.ReadFile(rgwConfPath())
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read RGW configuration: %w", ErrPlacementOperationFailed, err)
	}
	return conf, nil
}

func pruneRGWTLSGenerations() {
	conf, err := os.ReadFile(rgwConfPath())
	if err != nil && !os.IsNotExist(err) {
		return
	}
	certPath, keyPath := rgwConfTLSPaths(conf)
	keep := filepath.Dir(certPath)
	entries, err := os.ReadDir(rgwTLSRoot())
	if err != nil && !os.IsNotExist(err) {
		logger.Warnf("cannot inspect old RGW TLS generations: %v", err)
		return
	}
	for _, entry := range entries {
		dir := filepath.Join(rgwTLSRoot(), entry.Name())
		if dir != keep {
			err = os.RemoveAll(dir)
			if err != nil {
				logger.Warnf("cannot remove old RGW TLS generation: %v", err)
			}
		}
	}
	removeLegacyRGWTLSFiles(certPath, keyPath)
}

// removeLegacyRGWTLSFiles deletes the pre-generation flat server.crt/server.key
// pair, but only once radosgw.conf points elsewhere: "feat(rgw): reuse the
// member's own pair when TLS is asked for without one" reads this pair before
// the first apply migrates it into a generation directory, so removing it any
// earlier would break reuse.
func removeLegacyRGWTLSFiles(certPath, keyPath string) {
	for _, path := range []string{
		filepath.Join(constants.GetPathConst().SSLFilesPath, "server.crt"),
		filepath.Join(constants.GetPathConst().SSLFilesPath, "server.key"),
	} {
		if path == certPath || path == keyPath {
			continue
		}
		err := removeIgnoreMissing(path)
		if err != nil {
			logger.Warnf("cannot remove old RGW TLS file: %v", err)
		}
	}
}

// refreshPendingApplyMarker makes a journal that could not be cleared describe
// the configuration now confirmed, so a later rollback restores this state.
func refreshPendingApplyMarker() {
	radosgwConfMu.Lock()
	defer radosgwConfMu.Unlock()
	conf, err := os.ReadFile(rgwConfPath())
	if err == nil {
		err = writePendingApplyMarker(conf, true)
	}
	if err != nil {
		logger.Warnf("cannot refresh the pending RGW apply journal: %v", err)
	}
}

func finishRGWApply() error {
	err := removeIgnoreMissing(rgwPendingApplyPath())
	if err != nil {
		return fmt.Errorf("%w: cannot clear pending RGW apply: %w", ErrPlacementOperationFailed, err)
	}
	pruneRGWTLSGenerations()
	return nil
}

func prepareRGWKeyring() error {
	paths := constants.GetPathConst()
	keyringPath := filepath.Join(paths.DataPath, "radosgw", "ceph-radosgw.gateway")
	err := createRGWKeyringFunc(keyringPath)
	if err != nil {
		return fmt.Errorf("%w: cannot create RGW keyring: %w", ErrPlacementOperationFailed, err)
	}
	err = symlinkRGWKeyring(keyringPath, paths.ConfPath)
	if err != nil {
		return fmt.Errorf("%w: cannot link RGW keyring: %w", ErrPlacementOperationFailed, err)
	}
	return nil
}

// applyRGWFrontend publishes complete settings and starts or updates RGW.
// serviceStartMu is held by the caller; file writers take radosgwConfMu second.
// The returned rollback remains valid until the service record is committed.
func applyRGWFrontend(spec rgwFrontendSpec, monitors []string, restartOnChange bool) (*rgwRollback, error) {
	err := recoverPendingRGWApply()
	if err != nil {
		return nil, err
	}
	// Is the gateway running now? A rollback normally returns it to this state.
	activeErr := checkRGWActiveFunc()
	if activeErr != nil && !errors.Is(activeErr, errRGWInactive) {
		return nil, fmt.Errorf("%w: cannot inspect RGW service: %w", ErrPlacementOperationFailed, activeErr)
	}
	wasActive := activeErr == nil

	err = prepareRGWKeyring()
	if err != nil {
		return nil, err
	}
	paths := constants.GetPathConst()

	// Render the config we want. With TLS it points at the pair's hashed directory.
	monitors = formatIPv6(monitors)
	sort.Strings(monitors)
	var certPath, keyPath, genDir string
	if spec.ssl {
		genDir = spec.tlsGenDir()
		certPath = filepath.Join(genDir, "server.crt")
		keyPath = filepath.Join(genDir, "server.key")
	}
	config := map[string]any{
		"runDir": paths.RunPath, "monitors": strings.Join(monitors, ","),
		"rgwPort": spec.port, "sslPort": spec.sslPort,
		"rgwEndpoint": rgwEndpoint(spec.bindAddr, spec.port), "sslEndpoint": rgwEndpoint(spec.sslBindAddr, spec.sslPort),
		"sslCertificatePath": certPath, "sslPrivateKeyPath": keyPath,
	}
	desired, err := newRadosGWConfig(paths.ConfPath).RenderConfig(config)
	if err != nil {
		return nil, err
	}

	// Recovery finished before rendering or choosing this apply's rollback
	// target. Only monitor/run-directory updates can happen under this lock.
	radosgwConfMu.Lock()
	current, readErr := os.ReadFile(rgwConfPath())
	if readErr != nil && !os.IsNotExist(readErr) {
		radosgwConfMu.Unlock()
		return nil, fmt.Errorf("%w: cannot read RGW configuration: %w", ErrPlacementOperationFailed, readErr)
	}

	// What differs: the frontend line or the pair on disk?
	changed := readErr != nil || rgwFrontendLine(current) != rgwFrontendLine(desired)
	materialChanged := spec.ssl && !pairOnDisk(certPath, keyPath, spec.certPEM, spec.keyPEM)
	var rb *rgwRollback
	if changed || materialChanged {
		// Recovery made the current config the rollback baseline.
		rb = &rgwRollback{confPath: rgwConfPath(), prevConf: current, prevActive: wasActive}
		// The old TLS generation isn't stored as its own field; recover its
		// directory by parsing the frontends line out of this rollback's own
		// config text.
		previousCert, _ := rgwConfTLSPaths(rb.prevConf)
		if previousCert != "" {
			rb.prevGenDir = filepath.Dir(previousCert)
		}
		// What this attempt is about to publish, so restore can tell it apart
		// from prevGenDir and know which one is safe to delete.
		rb.publishedGenDir = genDir

		// Publish in a safe order: the pair, then the marker, then the config.
		if spec.ssl {
			// Idempotent: a repeat apply, or a generation a crash left
			// partial, is restaged safely rather than skipped.
			err = stageRGWTLSGeneration(genDir, spec.certPEM, spec.keyPEM)
		}
		if err == nil {
			err = writePendingApplyMarker(current, wasActive)
		}
		if err == nil && changed {
			// The monitor line on disk may be newer than the one rendered
			// before the lock was taken, so only the frontend line changes.
			if rgwFrontendLine(current) != "" {
				desired = replaceRGWFrontendLine(current, rgwFrontendLine(desired))
			}
			err = writeRGWFile(rgwConfPath(), desired, 0644)
		}
	}
	// Unlock before the restart and the readiness wait, which can take minutes.
	radosgwConfMu.Unlock()
	if err != nil {
		// A failed publish undoes whatever was written.
		return nil, fmt.Errorf("%w: cannot publish RGW frontend: %w", ErrPlacementOperationFailed, errors.Join(err, rb.restore()))
	}

	// Only the new change is deferred; any previous one was recovered above.
	if !restartOnChange {
		if rb == nil {
			return nil, finishRGWApply()
		}
		return rb, nil
	}

	// Start a stopped gateway, restart a changed one, leave the rest alone.
	if !wasActive || rb != nil {
		if rb != nil {
			rb.serviceChanged = true
		}
		if wasActive {
			err = restartRGWFunc()
		} else {
			err = startRGWFunc()
		}
	}

	// If the start or the readiness wait fails, put the previous config and
	// gateway back.
	if err == nil {
		err = checkRGWReadyFunc(spec)
	}
	if err != nil {
		restoreErr := rb.restore()
		if restoreErr == nil && rb != nil {
			// Any material this attempt was activating is gone with it.
			restoreErr = errors.New("previous configuration restored")
		}
		return nil, fmt.Errorf("%w: RGW frontend did not become ready: %w", ErrPlacementOperationFailed, errors.Join(err, restoreErr))
	}
	return rb, nil
}

func checkRGWActive() error {
	out, err := common.ProcessExec.RunCommand("snapctl", "services", "microceph.rgw")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == "microceph.rgw" {
			if fields[2] == "active" {
				return nil
			}
			if fields[2] == "inactive" {
				return errRGWInactive
			}
		}
	}
	return errors.New("cannot determine the RGW service state")
}

func checkRGWReady(spec rgwFrontendSpec) error {
	deadline := time.Now().Add(rgwReadyTimeout)
	for {
		err := checkRGWActiveFunc()
		if err == nil {
			err = checkRGWFrontendFunc(spec)
		}
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// checkRGWHTTPFrontend requires an S3 response, not just an open TCP port.
// A simple snap service is active while its wrapper still waits to exec RGW;
// another HTTP server on the requested port must not satisfy that window.
func checkRGWHTTPFrontend(conn net.Conn) error {
	defer conn.Close()
	err := conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err != nil {
		return err
	}
	request := &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Path: "/"},
		Host:   conn.RemoteAddr().String(),
		Close:  true,
	}
	err = request.Write(conn)
	if err != nil {
		return err
	}
	// Bound the entire response, including headers, from an unknown listener.
	response, err := http.ReadResponse(bufio.NewReader(io.LimitReader(conn, 64<<10)), request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	requestID := response.Header.Get("x-amz-request-id")
	if requestID == "" || (response.StatusCode != http.StatusOK && response.StatusCode != http.StatusForbidden) {
		return errors.New("RGW HTTP listener did not return a ready S3 response")
	}
	var body struct {
		XMLName   xml.Name
		Code      string
		RequestID string `xml:"RequestId"`
	}
	err = xml.NewDecoder(response.Body).Decode(&body)
	if err != nil {
		return fmt.Errorf("cannot decode RGW HTTP response: %w", err)
	}
	// Anonymous requests normally receive AccessDenied. A successful bucket
	// listing is also usable; neither requires creating a probe user or object.
	if response.StatusCode == http.StatusForbidden && body.XMLName.Local == "Error" && body.Code == "AccessDenied" && body.RequestID == requestID {
		return nil
	}
	if response.StatusCode == http.StatusOK && body.XMLName.Local == "ListAllMyBucketsResult" && body.XMLName.Space == "http://s3.amazonaws.com/doc/2006-03-01/" {
		return nil
	}
	return errors.New("RGW HTTP listener did not return a ready S3 response")
}

// rgwProbeHost returns the address the readiness probe dials. A gateway bound
// to one address does not answer on loopback, so the probe has to use that
// address; a wildcard address listens on loopback of its own family.
func rgwProbeHost(bindAddr string) string {
	ip := net.ParseIP(bindAddr)
	if ip == nil {
		return "127.0.0.1"
	}
	if ip.IsUnspecified() {
		if ip.To4() != nil {
			return "127.0.0.1"
		}
		return "::1"
	}
	return bindAddr
}

// Local readiness pins the supplied certificate, not a public DNS name or CA.
func checkRGWFrontend(spec rgwFrontendSpec) error {
	dialer := &net.Dialer{Timeout: time.Second}
	if spec.port != 0 {
		conn, err := dialer.Dial("tcp", net.JoinHostPort(rgwProbeHost(spec.bindAddr), strconv.Itoa(spec.port)))
		if err != nil {
			return err
		}
		err = checkRGWHTTPFrontend(conn)
		if err != nil {
			return err
		}
	}
	if !spec.ssl {
		return nil
	}
	// Match tls.X509KeyPair: skip other PEM types and pin the first certificate.
	var certificate *pem.Block
	rest := spec.certPEM
	for {
		certificate, rest = pem.Decode(rest)
		if certificate == nil {
			return errors.New("expected RGW certificate is unavailable")
		}
		if certificate.Type == "CERTIFICATE" {
			break
		}
	}
	conn, err := dialer.Dial("tcp", net.JoinHostPort(rgwProbeHost(spec.sslBindAddr), strconv.Itoa(spec.sslPort)))
	if err != nil {
		return err
	}
	defer conn.Close()
	err = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if err != nil {
		return err
	}
	client := tls.Client(conn, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, certificate.Bytes) {
				return errors.New("RGW did not load the expected certificate")
			}
			return nil
		},
	})
	return client.Handshake()
}

func removeIgnoreMissing(path string) error {
	err := os.Remove(path)
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// UpdateRGWCertificates saves a new pair and optionally restarts the gateway.
// A deferred restart leaves the journal so later reconciliation loads the pair.
func UpdateRGWCertificates(ctx context.Context, s interfaces.StateInterface, certificate, privateKey string, restart bool) error {
	cert, key, err := types.DecodeRGWCertificate(certificate, privateKey)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRgwFrontendInvalid, err)
	}
	serviceStartMu.Lock()
	defer serviceStartMu.Unlock()
	err = recoverPendingRGWApply()
	if err != nil {
		return err
	}
	err = checkRGWActiveFunc()
	if err != nil {
		return fmt.Errorf("%w: RGW is not running: %w", ErrPlacementOperationFailed, err)
	}
	conf, err := readRGWConf()
	if err != nil {
		return err
	}
	certPath, keyPath := rgwConfTLSPaths(conf)
	if certPath == "" || keyPath == "" {
		return fmt.Errorf("%w: RGW is not configured with TLS", ErrPlacementOperationFailed)
	}
	plain, secure, err := rgwConfListeners(conf)
	if err != nil {
		return err
	}
	monitors, err := GetMonitorAddresses(ctx, s)
	if err != nil {
		return err
	}
	// Keep the listeners the gateway already has; only the pair changes.
	spec := rgwFrontendSpec{bindAddr: plain.addr, port: plain.port, sslBindAddr: secure.addr, sslPort: secure.port, ssl: true, certPEM: cert, keyPEM: key}
	_, err = applyRGWFrontend(spec, monitors, restart)
	if err != nil || !restart {
		return err
	}
	return finishRGWApply()
}

// DisableRGW stops the gateway, drops its records, then deletes local files.
// The record is dropped first so a failure leaves files and record consistent,
// and the file cleanup tolerates leftovers so a retry converges.
func DisableRGW(ctx context.Context, s interfaces.StateInterface) error {
	serviceStartMu.Lock()
	defer serviceStartMu.Unlock()
	err := stopRGWFunc()
	if err != nil {
		return fmt.Errorf("%w: cannot stop RGW: %w", ErrPlacementOperationFailed, err)
	}
	err = removeServiceDatabase(ctx, s, "rgw")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPlacementOperationFailed, err)
	}
	paths := constants.GetPathConst()
	var failures []error
	err = removeIgnoreMissing(filepath.Join(paths.ConfPath, "ceph.client.radosgw.gateway.keyring"))
	if err != nil {
		failures = append(failures, err)
	}
	for _, dir := range []string{
		filepath.Join(paths.DataPath, "radosgw", "ceph-radosgw.gateway"),
		rgwTLSRoot(),
	} {
		err = os.RemoveAll(dir)
		if err != nil {
			failures = append(failures, err)
		}
	}
	for _, path := range []string{
		filepath.Join(paths.SSLFilesPath, "server.crt"),
		filepath.Join(paths.SSLFilesPath, "server.key"),
	} {
		err = removeIgnoreMissing(path)
		if err != nil {
			failures = append(failures, err)
		}
	}
	radosgwConfMu.Lock()
	for _, path := range []string{rgwConfPath(), rgwPendingApplyPath()} {
		err = removeIgnoreMissing(path)
		if err != nil {
			failures = append(failures, err)
		}
	}
	radosgwConfMu.Unlock()
	if len(failures) != 0 {
		return fmt.Errorf("%w: RGW cleanup failed: %w", ErrPlacementOperationFailed, errors.Join(failures...))
	}
	return nil
}

func startRGW() error {
	return snapStart("rgw", true)
}

func stopRGW() error {
	return snapStop("rgw", true)
}

func restartRGW() error {
	return snapRestart("rgw", false)
}

func createRGWKeyring(path string) error {
	err := os.MkdirAll(path, 0770)
	if err != nil {
		return err
	}
	keyring := filepath.Join(path, "keyring")
	_, err = os.Stat(keyring)
	if err == nil {
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	return genAuth(keyring, "client.radosgw.gateway", []string{"mon", "allow rw"}, []string{"osd", "allow rwx"})
}

func symlinkRGWKeyring(keyPath, confPath string) error {
	path := filepath.Join(confPath, "ceph.client.radosgw.gateway.keyring")
	target := filepath.Join(keyPath, "keyring")
	existing, err := os.Readlink(path)
	if err == nil && existing == target {
		return nil
	}
	err = removeIgnoreMissing(path)
	if err != nil {
		return err
	}
	return os.Symlink(target, path)
}
