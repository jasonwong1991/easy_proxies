package monitor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"easy_proxies/internal/version"
)

type updateFixture struct {
	server      *httptest.Server
	tag         string
	assetName   string
	archive     []byte
	checksums   string
	assetBase   string
	omitSums    bool
	releaseHits atomic.Int32
}

func newUpdateFixture(t *testing.T, tag string, binary []byte) *updateFixture {
	t.Helper()
	fixture := &updateFixture{tag: tag, assetName: fmt.Sprintf("easy_proxies_%s_%s_%s.tar.gz", tag, runtime.GOOS, runtime.GOARCH)}
	fixture.archive = updateArchive(t, binary)
	digest := sha256.Sum256(fixture.archive)
	fixture.checksums = fmt.Sprintf("%s  %s\n", hex.EncodeToString(digest[:]), fixture.assetName)

	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		fixture.releaseHits.Add(1)
		base := fixture.server.URL
		if fixture.assetBase != "" {
			base = fixture.assetBase
		}
		assets := []map[string]any{{"name": fixture.assetName, "browser_download_url": base + "/download/" + fixture.assetName, "size": len(fixture.archive)}}
		if !fixture.omitSums {
			assets = append(assets, map[string]any{"name": updateChecksumsName, "browser_download_url": base + "/download/" + updateChecksumsName, "size": len(fixture.checksums)})
		}
		writeJSON(w, map[string]any{
			"tag_name": fixture.tag, "draft": false, "prerelease": false,
			"html_url":     "https://github.com/jasonwong1991/easy_proxies/releases/tag/" + fixture.tag,
			"published_at": "2026-12-01T00:00:00Z", "assets": assets,
		})
	})
	mux.HandleFunc("/download/", func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case fixture.assetName:
			_, _ = w.Write(fixture.archive)
		case updateChecksumsName:
			_, _ = io.WriteString(w, fixture.checksums)
		default:
			http.NotFound(w, r)
		}
	})
	fixture.server = httptest.NewServer(mux)
	t.Cleanup(fixture.server.Close)
	return fixture
}

// updateArchive mirrors the release layout and adds entries that must never
// be installed: a config file and a traversal-style path.
func updateArchive(t *testing.T, binary []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	writer := tar.NewWriter(gzipWriter)
	entries := []struct {
		name string
		body []byte
	}{
		{"config.example.yaml", []byte("nodes_file: nodes.txt\n")},
		{"../easy_proxies", []byte("traversal-decoy")},
		{updateBinaryName, binary},
	}
	for _, entry := range entries {
		if err := writer.WriteHeader(&tar.Header{Name: entry.name, Mode: 0o755, Size: int64(len(entry.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(entry.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func newUpdateTestServer(t *testing.T, fixture *updateFixture) (*Server, string) {
	t.Helper()
	cfg, path := loadProxySettingsFixture(t)
	cfg.Management.Password = "update-test-management-password"
	s, _ := newProxySessionTestServer(t, cfg)
	s.logger = log.New(io.Discard, "", 0)
	s.updater.apiURL = fixture.server.URL + "/releases/latest"
	s.updater.containerized = func() bool { return true }
	s.updater.restartDelay = 5 * time.Millisecond
	return s, filepath.Dir(path)
}

func resolvedTestPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func setTestVersion(t *testing.T, value string) {
	t.Helper()
	original := version.Version
	version.Version = value
	t.Cleanup(func() { version.Version = original })
}

func waitForCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition was not met in time")
}

func TestUpdateStatusReportsNewerReleaseAndInstallTarget(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	s, _ := newUpdateTestServer(t, fixture)
	exe := filepath.Join(t.TempDir(), updateBinaryName)
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.updater.exe = func() (string, error) { return exe, nil }
	exe = resolvedTestPath(t, exe)

	status := s.updateStatusData(t.Context(), true)
	if status.Current != "v3.3.0" || status.Latest != "v3.4.0" || !status.UpdateAvailable {
		t.Fatalf("unexpected status: %+v", status)
	}
	if status.Install.Mode != "in-place" || status.Install.Target != exe || !status.Install.Available {
		t.Fatalf("unexpected install info: %+v", status.Install)
	}
	if status.Install.Asset != fixture.assetName || status.Install.RollbackAvailable {
		t.Fatalf("unexpected asset or rollback state: %+v", status.Install)
	}
	if status.ReleaseURL != "https://github.com/jasonwong1991/easy_proxies/releases/tag/v3.4.0" || len(status.Commands) != 2 {
		t.Fatalf("unexpected release metadata: %+v", status)
	}

	before := fixture.releaseHits.Load()
	if cached := s.updateStatusData(t.Context(), false); cached.Latest != "v3.4.0" || fixture.releaseHits.Load() != before {
		t.Fatalf("cached check was not reused: %+v", cached)
	}
}

func TestUpdateInstallsVerifiedBinaryAndKeepsRestorableBackup(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	s, _ := newUpdateTestServer(t, fixture)
	directory := t.TempDir()
	exe := filepath.Join(directory, updateBinaryName)
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.updater.exe = func() (string, error) { return exe, nil }
	exe = resolvedTestPath(t, exe)
	var restarts atomic.Int32
	s.updater.restart = func() { restarts.Add(1) }

	result, err := s.performUpdate(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Version != "v3.4.0" || result.Previous != "v3.3.0" || result.Mode != "in-place" || !result.Restarting || result.Backup != exe+updateBackupSuffix {
		t.Fatalf("unexpected result: %+v", result)
	}
	if body, _ := os.ReadFile(exe); string(body) != "new-binary" {
		t.Fatalf("installed binary = %q, want new-binary", body)
	}
	if body, _ := os.ReadFile(exe + updateBackupSuffix); string(body) != "old-binary" {
		t.Fatalf("backup = %q, want old-binary", body)
	}
	if info, err := os.Stat(exe); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %v (%v), want 0755", info.Mode().Perm(), err)
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 2 {
		t.Fatalf("update left temporary files behind: %d entries", len(entries))
	}
	waitForCondition(t, func() bool { return restarts.Load() == 1 })

	if !s.updater.busy.Load() {
		t.Fatal("successful update must stay locked until restart")
	}
	if _, err := s.performUpdate(t.Context()); err != errUpdateBusy {
		t.Fatalf("second update while awaiting restart: %v", err)
	}
	if _, err := s.rollbackUpdate(); err != errUpdateBusy {
		t.Fatalf("rollback while awaiting restart: %v", err)
	}
	if status := s.updateStatusData(t.Context(), false); status.Install.Available || status.Install.RollbackAvailable {
		t.Fatalf("pending restart should block further mutations: %+v", status.Install)
	}
	// A fresh process starts with an unlocked updater.
	s.updater.busy.Store(false)
	if status := s.updateStatusData(t.Context(), false); !status.Install.RollbackAvailable {
		t.Fatalf("rollback should be available after restart: %+v", status.Install)
	}
	if _, err := s.rollbackUpdate(); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(exe); string(body) != "old-binary" {
		t.Fatalf("rolled back binary = %q, want old-binary", body)
	}
	waitForCondition(t, func() bool { return restarts.Load() == 2 })
}

func TestUpdateRejectsChecksumMismatchAndKeepsCurrentBinary(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	fixture.checksums = fmt.Sprintf("%s  %s\n", strings.Repeat("0", 64), fixture.assetName)
	s, _ := newUpdateTestServer(t, fixture)
	directory := t.TempDir()
	exe := filepath.Join(directory, updateBinaryName)
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.updater.exe = func() (string, error) { return exe, nil }
	var restarts atomic.Int32
	s.updater.restart = func() { restarts.Add(1) }

	if _, err := s.performUpdate(t.Context()); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected checksum failure, got %v", err)
	}
	if body, _ := os.ReadFile(exe); string(body) != "old-binary" {
		t.Fatalf("current binary changed to %q", body)
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 1 {
		t.Fatalf("failed update left %d entries, want only the running binary", len(entries))
	}
	if restarts.Load() != 0 {
		t.Fatal("failed update must not restart the process")
	}
}

func TestUpdateUsesConfigDirWhenRuntimeDirectoryIsNotWritable(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	s, configDir := newUpdateTestServer(t, fixture)
	s.updater.exe = func() (string, error) { return filepath.Join(t.TempDir(), "missing", updateBinaryName), nil }
	var restarts atomic.Int32
	s.updater.restart = func() { restarts.Add(1) }

	candidate := filepath.Join(configDir, "bin", updateBinaryName)
	if status := s.updateStatusData(t.Context(), true); status.Install.Mode != "config-dir" || status.Install.Target != candidate {
		t.Fatalf("unexpected install target: %+v", status.Install)
	}
	if _, err := s.performUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(candidate); string(body) != "new-binary" {
		t.Fatalf("installed candidate = %q, want new-binary", body)
	}
	waitForCondition(t, func() bool { return restarts.Load() == 1 })
	s.updater.busy.Store(false)

	if _, err := s.rollbackUpdate(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(candidate); !os.IsNotExist(err) {
		t.Fatalf("rollback should remove the candidate, stat error = %v", err)
	}
}

func TestUpdateRefusesConfigDirInstallWithoutAnEntrypointLauncher(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	s, _ := newUpdateTestServer(t, fixture)
	s.updater.containerized = func() bool { return false }
	s.updater.exe = func() (string, error) { return filepath.Join(t.TempDir(), "missing", updateBinaryName), nil }

	status := s.updateStatusData(t.Context(), true)
	if status.Install.Mode != "unavailable" || status.Install.Available || !strings.Contains(status.Install.Reason, "非容器部署") {
		t.Fatalf("expected an explained refusal outside containers: %+v", status.Install)
	}
	if _, err := s.performUpdate(t.Context()); err == nil {
		t.Fatal("expected the update to be refused")
	}
}

func TestUpdateRefusesUntrustedOrUnverifiableAssets(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	for name, prepare := range map[string]func(*updateFixture){
		"foreign asset host": func(f *updateFixture) { f.assetBase = "https://evil.example" },
		"missing checksums":  func(f *updateFixture) { f.omitSums = true },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
			prepare(fixture)
			s, _ := newUpdateTestServer(t, fixture)
			directory := t.TempDir()
			exe := filepath.Join(directory, updateBinaryName)
			if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			s.updater.exe = func() (string, error) { return exe, nil }

			status := s.updateStatusData(t.Context(), true)
			if status.UpdateAvailable != true || status.Install.Available || status.Install.Reason == "" {
				t.Fatalf("expected an explained refusal: %+v", status.Install)
			}
			if _, err := s.performUpdate(t.Context()); err == nil {
				t.Fatal("expected the update to be refused")
			}
			if body, _ := os.ReadFile(exe); string(body) != "old-binary" {
				t.Fatalf("binary changed to %q", body)
			}
		})
	}
}

func TestUpdateSkipsReleasesThatAreNotNewer(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.3.0", []byte("same-binary"))
	s, _ := newUpdateTestServer(t, fixture)
	s.updater.exe = func() (string, error) { return filepath.Join(t.TempDir(), updateBinaryName), nil }

	if status := s.updateStatusData(t.Context(), true); status.UpdateAvailable || status.Install.Available {
		t.Fatalf("equal release must not offer an update: %+v", status)
	}
	if _, err := s.performUpdate(t.Context()); err == nil || !strings.Contains(err.Error(), "已是最新") {
		t.Fatalf("expected an up-to-date error, got %v", err)
	}
}

func TestUpdateEndpointsRequireConfirmationAndScope(t *testing.T) {
	setTestVersion(t, "v3.3.0")
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	s, _ := newUpdateTestServer(t, fixture)
	s.updater.exe = func() (string, error) { return filepath.Join(t.TempDir(), "missing", updateBinaryName), nil }
	session, err := s.createSession()
	if err != nil {
		t.Fatal(err)
	}

	w := aiTestHTTPRequest(t, s, session.Token, http.MethodGet, "/api/version", "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/version: %d %s", w.Code, w.Body.String())
	}
	if status := decodeProxyResponse(t, w); status["current"] != "v3.3.0" || status["update_available"] != true {
		t.Fatalf("unexpected status payload: %v", status)
	}
	if w := aiTestHTTPRequest(t, s, session.Token, http.MethodPost, "/api/version/update", `{}`); w.Code != http.StatusBadRequest {
		t.Fatalf("update without confirmation: %d", w.Code)
	}
	if w := aiTestHTTPRequest(t, s, session.Token, http.MethodPost, "/api/version/rollback", `{"confirm":false}`); w.Code != http.StatusBadRequest {
		t.Fatalf("rollback without confirmation: %d", w.Code)
	}

	readToken := aiTestToken(t, s, "read")
	aiTestRESTError(t, aiTestHTTPRequest(t, s, readToken, http.MethodPost, "/api/v1/tools/update_image", `{"confirm":true}`), http.StatusForbidden, "insufficient_scope")
	aiTestRESTError(t, aiTestHTTPRequest(t, s, readToken, http.MethodPost, "/api/v1/tools/rollback_update", `{"confirm":true}`), http.StatusForbidden, "insufficient_scope")
	writeToken := aiTestToken(t, s, "read", "write")
	aiTestRESTError(t, aiTestHTTPRequest(t, s, writeToken, http.MethodPost, "/api/v1/tools/update_image", `{}`), http.StatusBadRequest, "invalid_arguments")

	if data := aiTestCall(t, s, "get_version", `{}`); data["current"] != "v3.3.0" || data["latest"] != "v3.4.0" {
		t.Fatalf("get_version returned %v", data)
	}

	s.updater.busy.Store(true)
	if w := aiTestHTTPRequest(t, s, session.Token, http.MethodPost, "/api/version/update", `{"confirm":true}`); w.Code != http.StatusConflict {
		t.Fatalf("concurrent update: %d %s", w.Code, w.Body.String())
	}
	s.updater.busy.Store(false)
}

func TestUpdateHelpersValidateAssetsAndChecksums(t *testing.T) {
	fixture := newUpdateFixture(t, "v3.4.0", []byte("new-binary"))
	asset, sums, err := selectUpdateAssets(&updateRelease{TagName: "v3.4.0", Assets: []updateAsset{
		{Name: fixture.assetName, URL: "https://github.com/o/r/releases/download/v3.4.0/" + fixture.assetName, Size: 10},
		{Name: updateChecksumsName, URL: "https://github.com/o/r/releases/download/v3.4.0/" + updateChecksumsName, Size: 10},
	}})
	if err != nil || asset.Name != fixture.assetName || sums.Name != updateChecksumsName {
		t.Fatalf("selectUpdateAssets = %+v, %+v, %v", asset, sums, err)
	}
	if _, _, err := selectUpdateAssets(&updateRelease{TagName: "v3.4.0"}); err == nil {
		t.Fatal("missing platform archive must be refused")
	}

	digest := strings.Repeat("a", 64)
	content := "# comment\n" + digest + "  other.tar.gz\n" + digest + " *binary.tar.gz\n"
	if got, err := checksumFor(content, "binary.tar.gz"); err != nil || got != digest {
		t.Fatalf("checksumFor = %q, %v", got, err)
	}
	if _, err := checksumFor(content, "missing.tar.gz"); err == nil {
		t.Fatal("unknown asset must not resolve a checksum")
	}
	if _, err := checksumFor("not-a-digest  binary.tar.gz\n", "binary.tar.gz"); err == nil {
		t.Fatal("malformed digest must be refused")
	}
}

func TestUpdateMutationsRequireManagementLogin(t *testing.T) {
	fixture := newUpdateFixture(t, "v4.0.1", []byte("new"))
	s, _ := newUpdateTestServer(t, fixture)
	for _, password := range []string{"", "configured"} {
		s.cfgMu.Lock()
		s.setPasswordLocked(password)
		s.cfgMu.Unlock()
		for _, path := range []string{"/api/version/update", "/api/version/rollback"} {
			w := aiTestHTTPRequest(t, s, "", http.MethodPost, path, `{"confirm":true}`)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("password=%q %s: %d %s", password, path, w.Code, w.Body.String())
			}
		}
	}
	if fixture.releaseHits.Load() != 0 {
		t.Fatal("unauthenticated mutation reached release lookup")
	}
}

func TestPasswordlessVersionStatusDoesNotOfferMutation(t *testing.T) {
	setTestVersion(t, "v4.0.0")
	fixture := newUpdateFixture(t, "v4.0.1", []byte("new"))
	s, dir := newUpdateTestServer(t, fixture)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", updateBinaryName), []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.cfgMu.Lock()
	s.setPasswordLocked("")
	s.cfgMu.Unlock()
	status := s.updateStatusData(t.Context(), true)
	if !status.UpdateAvailable || status.Install.Available || status.Install.RollbackAvailable || !strings.Contains(status.Install.Reason, "管理密码") {
		t.Fatalf("passwordless capabilities: %+v", status)
	}
}

func TestConfigVolumeRollbackRestoresImmediatePreviousRelease(t *testing.T) {
	setTestVersion(t, "v4.0.1")
	fixture := newUpdateFixture(t, "v4.0.2", []byte("v4.0.2"))
	s, dir := newUpdateTestServer(t, fixture)
	candidate := filepath.Join(dir, "bin", updateBinaryName)
	if err := os.MkdirAll(filepath.Dir(candidate), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(candidate, []byte("v4.0.1"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.updater.exe = func() (string, error) { return candidate, nil }
	restarted := make(chan struct{}, 2)
	s.updater.restart = func() { restarted <- struct{}{} }
	if _, err := s.performUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-restarted:
	case <-time.After(time.Second):
		t.Fatal("restart not scheduled")
	}
	s.updater.busy.Store(false)
	result, err := s.rollbackUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if result["kind"] != "backup" {
		t.Fatalf("unexpected rollback target: %v", result)
	}
	if data, err := os.ReadFile(candidate); err != nil || string(data) != "v4.0.1" {
		t.Fatalf("immediate previous version not restored: %q %v", data, err)
	}
	if _, err := os.Stat(candidate + updateBackupSuffix); !os.IsNotExist(err) {
		t.Fatalf("backup was not consumed: %v", err)
	}
	if !s.updater.busy.Load() {
		t.Fatal("rollback must remain locked until restart")
	}
	select {
	case <-restarted:
	case <-time.After(time.Second):
		t.Fatal("rollback restart not scheduled")
	}
}

func TestUpdateRejectsMisclassifiedPrerelease(t *testing.T) {
	setTestVersion(t, "v4.0.0")
	fixture := newUpdateFixture(t, "v4.1.0-rc.1", []byte("rc"))
	s, _ := newUpdateTestServer(t, fixture)
	if status := s.updateStatusData(t.Context(), true); status.UpdateAvailable || status.Install.Available {
		t.Fatalf("misclassified RC entered stable channel: %+v", status)
	}
	if _, err := s.performUpdate(t.Context()); err == nil {
		t.Fatal("RC install was accepted")
	}
	if s.updater.busy.Load() {
		t.Fatal("failed update did not release lock")
	}
}

func TestAuthReportsRuntimeIdentityWithoutReleaseLookup(t *testing.T) {
	setTestVersion(t, "v4.0.0")
	fixture := newUpdateFixture(t, "v4.0.1", []byte("new"))
	s, _ := newUpdateTestServer(t, fixture)
	w := aiTestHTTPRequest(t, s, "", http.MethodGet, "/api/auth", "")
	body := decodeProxyResponse(t, w)
	if body["version"] != "v4.0.0" || body["instance_id"] != s.updater.instanceID || body["authenticated"] != false {
		t.Fatalf("runtime identity: %v", body)
	}
	if fixture.releaseHits.Load() != 0 {
		t.Fatal("runtime polling contacted release service")
	}
}
