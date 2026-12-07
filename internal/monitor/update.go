package monitor

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"easy_proxies/internal/version"
)

const (
	updateAPIDefault     = "https://api.github.com/repos/jasonwong1991/easy_proxies/releases/latest"
	updateCacheTTL       = time.Hour
	updateCheckTimeout   = 20 * time.Second
	updateInstallTimeout = 5 * time.Minute
	updateReleaseLimit   = 2 << 20
	updateChecksumLimit  = 64 << 10
	updateAssetLimit     = 256 << 20
	updateBinaryLimit    = 512 << 20
	updateRestartDelay   = 2 * time.Second
	updateBinaryName     = "easy_proxies"
	updateChecksumsName  = "checksums.txt"
	updateBackupSuffix   = ".backup"
)

var errUpdateBusy = errors.New("已有更新任务在进行中或正在等待重启")
var updateInstanceID = fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())

type updateAsset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

type updateRelease struct {
	TagName     string        `json:"tag_name"`
	HTMLURL     string        `json:"html_url"`
	PublishedAt string        `json:"published_at"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Assets      []updateAsset `json:"assets"`
}

type updateInstall struct {
	Mode              string `json:"mode"`
	Target            string `json:"target,omitempty"`
	Reason            string `json:"reason,omitempty"`
	Asset             string `json:"asset,omitempty"`
	AssetSize         int64  `json:"asset_size,omitempty"`
	Available         bool   `json:"available"`
	RollbackAvailable bool   `json:"rollback_available"`
	RestartRequired   bool   `json:"restart_required"`
}

type updateStatus struct {
	InstanceID      string        `json:"instance_id"`
	Current         string        `json:"current"`
	Commit          string        `json:"commit,omitempty"`
	BuildDate       string        `json:"build_date,omitempty"`
	Latest          string        `json:"latest,omitempty"`
	UpdateAvailable bool          `json:"update_available"`
	ReleaseURL      string        `json:"release_url,omitempty"`
	PublishedAt     string        `json:"published_at,omitempty"`
	CheckedAt       time.Time     `json:"checked_at,omitzero"`
	CheckError      string        `json:"check_error,omitempty"`
	Install         updateInstall `json:"install"`
	Commands        []string      `json:"commands"`
}

type updateResult struct {
	InstanceID string `json:"instance_id"`
	Version    string `json:"version"`
	Previous   string `json:"previous,omitempty"`
	Mode       string `json:"mode"`
	Target     string `json:"target"`
	Backup     string `json:"backup,omitempty"`
	SHA256     string `json:"sha256"`
	Restarting bool   `json:"restarting"`
}

// updater owns release lookups, verified downloads and the restart hand-off.
type updater struct {
	mu            sync.Mutex
	release       *updateRelease
	checked       time.Time
	busy          atomic.Bool
	instanceID    string
	apiURL        string
	client        *http.Client
	exe           func() (string, error)
	configDir     func() string
	containerized func() bool
	restart       func()
	restartDelay  time.Duration
}

func newUpdater() *updater {
	api := strings.TrimSpace(os.Getenv("EASY_PROXIES_UPDATE_API"))
	if api == "" {
		api = updateAPIDefault
	}
	return &updater{
		apiURL:     api,
		instanceID: updateInstanceID,
		client: &http.Client{Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			MaxIdleConns:          2, MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second,
		}},
		exe:           os.Executable,
		containerized: containerizedDefault,
		restart:       restartSelf,
		restartDelay:  updateRestartDelay,
	}
}

// containerizedDefault reports whether an entrypoint-style launcher exists that
// can pick a newer binary from the configuration volume after a restart.
func containerizedDefault() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

// restartSelf asks the process to shut down gracefully so the supervisor
// (Docker restart policy, systemd, supervisor) starts the new binary.
func restartSelf() {
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		os.Exit(0)
	}
}

func (u *updater) scheduleRestart() {
	delay := u.restartDelay
	if delay <= 0 {
		delay = updateRestartDelay
	}
	time.AfterFunc(delay, u.restart)
}

func (u *updater) checkedAt() time.Time {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.checked
}

// check returns the latest release, reusing a recent result unless forced.
func (u *updater) check(ctx context.Context, force bool) (*updateRelease, error) {
	u.mu.Lock()
	if !force && u.release != nil && time.Since(u.checked) < updateCacheTTL {
		release := u.release
		u.mu.Unlock()
		return release, nil
	}
	u.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, updateCheckTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.apiURL, nil)
	if err != nil {
		return nil, errors.New("更新检查地址无效")
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "easy_proxies-update-check")
	// Only the official API may receive a token, never a custom endpoint.
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		if parsed, err := url.Parse(u.apiURL); err == nil && parsed.Host == "api.github.com" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
	}
	response, err := u.client.Do(request)
	if err != nil {
		return nil, errors.New("无法连接发布服务")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("发布服务返回 HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, updateReleaseLimit+1))
	if err != nil {
		return nil, errors.New("读取发布信息失败")
	}
	if len(data) > updateReleaseLimit {
		return nil, errors.New("发布信息过大")
	}
	var release updateRelease
	if err := json.Unmarshal(data, &release); err != nil {
		return nil, errors.New("发布信息格式无效")
	}
	release.TagName = strings.TrimSpace(release.TagName)
	if release.TagName == "" || release.Draft {
		return nil, errors.New("发布服务未返回可用版本")
	}
	if !validReleaseURL(release.HTMLURL) {
		release.HTMLURL = ""
	}
	for index := range release.Assets {
		if !u.validAssetURL(release.Assets[index].URL) {
			release.Assets[index].URL = ""
		}
	}
	u.mu.Lock()
	u.release, u.checked = &release, time.Now()
	u.mu.Unlock()
	return &release, nil
}

func validReleaseURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme != "https" || parsed.User != nil {
		return false
	}
	return isGitHubHost(parsed.Hostname())
}

func isGitHubHost(host string) bool {
	host = strings.ToLower(host)
	return host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".githubusercontent.com")
}

// validAssetURL accepts GitHub release downloads and, for a self-hosted
// release mirror, assets served from the same origin as the configured API.
func (u *updater) validAssetURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.User != nil {
		return false
	}
	if parsed.Scheme == "https" && isGitHubHost(parsed.Hostname()) {
		return true
	}
	api, err := url.Parse(u.apiURL)
	if err != nil || api.Host == "" {
		return false
	}
	return parsed.Scheme == api.Scheme && strings.EqualFold(parsed.Host, api.Host)
}

// selectUpdateAssets picks the archive for this platform plus its checksums.
func selectUpdateAssets(release *updateRelease) (updateAsset, updateAsset, error) {
	suffix := fmt.Sprintf("%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	var asset, checksums updateAsset
	for _, item := range release.Assets {
		if item.Name == updateChecksumsName && checksums.Name == "" {
			checksums = item
			continue
		}
		if asset.Name == "" && strings.HasSuffix(item.Name, suffix) {
			asset = item
		}
	}
	if asset.Name == "" {
		return asset, checksums, fmt.Errorf("该版本未提供 %s/%s 二进制资产，请改用 docker compose pull", runtime.GOOS, runtime.GOARCH)
	}
	if asset.URL == "" || checksums.Name == "" || checksums.URL == "" {
		return asset, checksums, errors.New("该版本缺少可校验的下载地址或 checksums.txt，拒绝更新")
	}
	if asset.Size <= 0 || asset.Size > updateAssetLimit {
		return asset, checksums, errors.New("二进制资产大小异常，拒绝更新")
	}
	return asset, checksums, nil
}

// target resolves where a new binary can be installed.
func (u *updater) target() (mode, path, reason string) {
	if exe, err := u.exe(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		if dirWritable(filepath.Dir(exe)) {
			return "in-place", exe, ""
		}
	}
	if dir := u.configDir(); dir != "" && dirWritable(dir) {
		if u.containerized != nil && !u.containerized() {
			return "unavailable", "", "运行目录不可写，且非容器部署没有入口脚本切换新版本；请手动替换二进制或改用 Docker"
		}
		return "config-dir", filepath.Join(dir, "bin", updateBinaryName), ""
	}
	return "unavailable", "", "运行目录和配置目录都不可写，无法自动更新"
}

func (u *updater) rollbackTarget() (kind, path string) {
	if dir := u.configDir(); dir != "" {
		candidate := filepath.Join(dir, "bin", updateBinaryName)
		if info, err := os.Stat(candidate + updateBackupSuffix); err == nil && info.Mode().IsRegular() {
			return "backup", candidate + updateBackupSuffix
		}
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return "config-dir", candidate
		}
	}
	if exe, err := u.exe(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		backup := exe + updateBackupSuffix
		if info, err := os.Stat(backup); err == nil && !info.IsDir() {
			return "backup", backup
		}
	}
	return "", ""
}

func dirWritable(dir string) bool {
	if dir == "" {
		return false
	}
	probe, err := os.CreateTemp(dir, ".easy-proxies-write-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	return os.Remove(name) == nil
}

func (s *Server) updateConfigDir() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	if s.cfgSrc == nil {
		return ""
	}
	path := strings.TrimSpace(s.cfgSrc.FilePath())
	if path == "" {
		return ""
	}
	return filepath.Dir(path)
}

func updateCommands() []string {
	return []string{
		"docker compose pull easy_proxies",
		"docker compose up -d --force-recreate easy_proxies",
	}
}

func (s *Server) updateStatusData(ctx context.Context, force bool) updateStatus {
	current := version.Current()
	status := updateStatus{
		InstanceID: s.updater.instanceID,
		Current:    current,
		Commit:     version.Commitish(),
		BuildDate:  version.BuildDate(),
		Commands:   updateCommands(),
	}
	mode, target, reason := s.updater.target()
	install := updateInstall{Mode: mode, Target: target, Reason: reason, RestartRequired: true}
	password, _ := s.aiAuthConfig()
	busy := s.updater.busy.Load()
	if password == "" {
		install.Reason = "请先设置管理密码并登录，才可更新或回退程序"
	} else if busy {
		install.Reason = errUpdateBusy.Error()
	}
	if kind, _ := s.updater.rollbackTarget(); kind != "" && password != "" && !busy {
		install.RollbackAvailable = true
	}
	release, err := s.updater.check(ctx, force)
	if err != nil {
		status.CheckError = "检查更新失败：" + err.Error()
		status.Install = install
		return status
	}
	status.Latest = release.TagName
	status.ReleaseURL = release.HTMLURL
	status.PublishedAt = release.PublishedAt
	status.CheckedAt = s.updater.checkedAt()
	if newer, ok := version.Compare(release.TagName, current); ok && newer > 0 && !release.Prerelease && !version.IsPrerelease(release.TagName) {
		status.UpdateAvailable = true
	}
	asset, _, assetErr := selectUpdateAssets(release)
	if assetErr == nil {
		install.Asset, install.AssetSize = asset.Name, asset.Size
	} else if status.UpdateAvailable && install.Reason == "" {
		install.Reason = assetErr.Error()
	}
	install.Available = status.UpdateAvailable && mode != "unavailable" && assetErr == nil && password != "" && !busy
	if install.Reason == "" && !status.UpdateAvailable {
		install.Reason = "当前已是最新版本"
	}
	status.Install = install
	return status
}

func (s *Server) performUpdate(ctx context.Context) (updateResult, error) {
	u := s.updater
	if !u.busy.CompareAndSwap(false, true) {
		return updateResult{}, errUpdateBusy
	}
	restartPending := false
	defer func() {
		if !restartPending {
			u.busy.Store(false)
		}
	}()

	release, err := u.check(ctx, true)
	if err != nil {
		return updateResult{}, fmt.Errorf("检查更新失败：%w", err)
	}
	current := version.Current()
	newer, comparable := version.Compare(release.TagName, current)
	if !comparable {
		return updateResult{}, fmt.Errorf("当前版本 %s 无法与最新发布 %s 比较，请使用 docker compose pull", current, release.TagName)
	}
	if newer <= 0 || release.Prerelease || version.IsPrerelease(release.TagName) {
		return updateResult{}, fmt.Errorf("当前版本 %s 已是最新（最新发布 %s）", current, release.TagName)
	}
	asset, checksums, err := selectUpdateAssets(release)
	if err != nil {
		return updateResult{}, err
	}
	mode, target, reason := u.target()
	if mode == "unavailable" {
		return updateResult{}, errors.New(reason)
	}

	ctx, cancel := context.WithTimeout(ctx, updateInstallTimeout)
	defer cancel()
	sums, err := u.fetch(ctx, checksums.URL, updateChecksumLimit)
	if err != nil {
		return updateResult{}, fmt.Errorf("下载校验文件失败：%w", err)
	}
	expected, err := checksumFor(string(sums), asset.Name)
	if err != nil {
		return updateResult{}, err
	}
	directory := filepath.Dir(target)
	if mode == "config-dir" {
		if err := os.MkdirAll(directory, 0o755); err != nil {
			return updateResult{}, fmt.Errorf("创建更新目录失败：%w", err)
		}
	}
	archive, digest, err := u.download(ctx, asset, directory)
	if err != nil {
		return updateResult{}, err
	}
	defer os.Remove(archive)
	if digest != expected {
		return updateResult{}, errors.New("SHA-256 校验失败，已丢弃下载内容并保留当前版本")
	}
	staged := archive + ".bin"
	if err := extractUpdateBinary(archive, staged); err != nil {
		return updateResult{}, err
	}
	defer os.Remove(staged)
	backup, err := installUpdateBinary(mode, target, staged)
	if err != nil {
		return updateResult{}, err
	}
	s.logger.Printf("Update installed version=%s previous=%s mode=%s target=%s", release.TagName, current, mode, target)
	restartPending = true
	u.scheduleRestart()
	return updateResult{
		InstanceID: u.instanceID, Version: release.TagName, Previous: current, Mode: mode, Target: target,
		Backup: backup, SHA256: digest, Restarting: true,
	}, nil
}

func (s *Server) rollbackUpdate() (map[string]any, error) {
	u := s.updater
	if !u.busy.CompareAndSwap(false, true) {
		return nil, errUpdateBusy
	}
	restartPending := false
	defer func() {
		if !restartPending {
			u.busy.Store(false)
		}
	}()

	kind, path := u.rollbackTarget()
	switch kind {
	case "config-dir":
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("删除已安装的更新失败：%w", err)
		}
	case "backup":
		if err := os.Rename(path, strings.TrimSuffix(path, updateBackupSuffix)); err != nil {
			return nil, fmt.Errorf("恢复上一版本失败：%w", err)
		}
	default:
		return nil, errors.New("没有可回退的版本：未发现已安装的更新或备份")
	}
	s.logger.Printf("Update rolled back kind=%s path=%s", kind, path)
	restartPending = true
	u.scheduleRestart()
	return map[string]any{"instance_id": u.instanceID, "rolled_back": true, "kind": kind, "path": path, "restarting": true}, nil
}

func (u *updater) fetch(ctx context.Context, rawURL string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, errors.New("下载地址无效")
	}
	request.Header.Set("User-Agent", "easy_proxies-update-check")
	response, err := u.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("文件过大")
	}
	return data, nil
}

func (u *updater) download(ctx context.Context, asset updateAsset, directory string) (string, string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.URL, nil)
	if err != nil {
		return "", "", errors.New("下载地址无效")
	}
	request.Header.Set("User-Agent", "easy_proxies-update-check")
	response, err := u.client.Do(request)
	if err != nil {
		return "", "", fmt.Errorf("下载新版本失败：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("下载新版本失败：HTTP %d", response.StatusCode)
	}
	temp, err := os.CreateTemp(directory, ".easy-proxies-download-*")
	if err != nil {
		return "", "", fmt.Errorf("无法写入更新目录：%w", err)
	}
	name := temp.Name()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(temp, hash), io.LimitReader(response.Body, updateAssetLimit+1))
	if err == nil && written > updateAssetLimit {
		err = errors.New("下载内容超过大小上限")
	}
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(name)
		return "", "", fmt.Errorf("下载新版本失败：%w", err)
	}
	return name, hex.EncodeToString(hash.Sum(nil)), nil
}

func checksumFor(content, name string) (string, error) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		digest := strings.ToLower(fields[0])
		if !aiValidHex(digest, sha256.Size) {
			return "", errors.New("校验文件格式无效")
		}
		return digest, nil
	}
	return "", fmt.Errorf("校验文件中没有 %s 的 SHA-256", name)
}

// extractUpdateBinary writes the easy_proxies entry of a .tar.gz to dest.
func extractUpdateBinary(archive, dest string) error {
	file, err := os.Open(archive)
	if err != nil {
		return errors.New("无法读取下载的压缩包")
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return errors.New("下载内容不是有效的 gzip 压缩包")
	}
	defer gzipReader.Close()
	reader := tar.NewReader(gzipReader)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("压缩包已损坏")
		}
		if header.Typeflag != tar.TypeReg || filepath.Clean(header.Name) != updateBinaryName {
			continue
		}
		out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			return fmt.Errorf("无法写入新版本：%w", err)
		}
		written, err := io.Copy(out, io.LimitReader(reader, updateBinaryLimit+1))
		if err == nil && written > updateBinaryLimit {
			err = errors.New("解压后的文件超过大小上限")
		}
		if err == nil {
			err = out.Sync()
		}
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(dest)
			return fmt.Errorf("写入新版本失败：%w", err)
		}
		if err := os.Chmod(dest, 0o755); err != nil {
			return fmt.Errorf("无法设置可执行权限：%w", err)
		}
		return nil
	}
	return errors.New("压缩包中没有 easy_proxies 可执行文件")
}

// installUpdateBinary swaps the staged binary in, keeping a restorable backup.
func installUpdateBinary(mode, target, staged string) (string, error) {
	if mode == "in-place" {
		if _, err := os.Stat(target); err == nil {
			backup := target + updateBackupSuffix
			if err := os.Rename(target, backup); err != nil {
				return "", fmt.Errorf("备份当前版本失败：%w", err)
			}
			if err := os.Rename(staged, target); err != nil {
				_ = os.Rename(backup, target)
				return "", fmt.Errorf("替换失败，已恢复原版本：%w", err)
			}
			return backup, nil
		}
	}
	if err := os.Rename(staged, target); err != nil {
		return "", fmt.Errorf("安装新版本失败：%w", err)
	}
	return "", nil
}

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, s.updateStatusData(r.Context(), r.URL.Query().Get("refresh") == "1"))
}

func (s *Server) requireUpdateSession(w http.ResponseWriter, r *http.Request) bool {
	password, _ := s.aiAuthConfig()
	if password == "" || !s.validateSession(requestSessionToken(r)) {
		writeStatusJSON(w, http.StatusUnauthorized, map[string]any{"error": "请先设置管理密码并登录，才可更新或回退程序"})
		return false
	}
	return true
}

func (s *Server) handleVersionUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.requireUpdateSession(w, r) {
		return
	}
	var request struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeManagementJSON(w, r, 4096, &request); err != nil || !request.Confirm {
		writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "更新会中断所有连接并重启进程，请确认后重试"})
		return
	}
	result, err := s.performUpdate(r.Context())
	if err != nil {
		writeUpdateError(w, err)
		return
	}
	writeJSON(w, result)
}

func (s *Server) handleVersionRollback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.requireUpdateSession(w, r) {
		return
	}
	var request struct {
		Confirm bool `json:"confirm"`
	}
	if err := decodeManagementJSON(w, r, 4096, &request); err != nil || !request.Confirm {
		writeStatusJSON(w, http.StatusBadRequest, map[string]any{"error": "回退会重启进程并中断连接，请确认后重试"})
		return
	}
	result, err := s.rollbackUpdate()
	if err != nil {
		writeUpdateError(w, err)
		return
	}
	writeJSON(w, result)
}

func writeUpdateError(w http.ResponseWriter, err error) {
	status := http.StatusUnprocessableEntity
	if errors.Is(err, errUpdateBusy) {
		status = http.StatusConflict
	}
	writeStatusJSON(w, status, map[string]any{"error": err.Error()})
}

func updateToolError(err error) *aiError {
	if errors.Is(err, errUpdateBusy) {
		return aiFailure(http.StatusConflict, "busy", err.Error())
	}
	return aiFailure(http.StatusUnprocessableEntity, "update_failed", err.Error())
}
