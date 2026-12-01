package appstore

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jellydn/knulli-app-store/internal/catalog"
	"github.com/jellydn/knulli-app-store/internal/diagnostics"
	"github.com/jellydn/knulli-app-store/internal/installer"
	"github.com/jellydn/knulli-app-store/internal/manifest"
	"github.com/jellydn/knulli-app-store/internal/platform"
	"github.com/jellydn/knulli-app-store/internal/safefs"
)

func TestServiceExposesOnlyReviewedPackagesAsActionable(t *testing.T) {
	indexPath := filepath.Join(t.TempDir(), "index.json")
	index, err := catalogForTest()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeIndexForTest(index, indexPath); err != nil {
		t.Fatal(err)
	}
	service, err := Open(indexPath, installer.Manager{Root: t.TempDir()}.WithPlatform(platform.Info{
		Firmware: "knulli", Version: "scarab", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "sdl2-gfx", "libc", "libresolv", "libpthread", "python3", "python3.12", "pygame", "portmaster", "libm", "retroarch", "libretro-prboom", "libretro-mgba", "libretro-arduous"}, Device: "trimui-smart-pro", Resolution: "1280x720",
	}))
	if err != nil {
		t.Fatal(err)
	}
	items, err := service.Items(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 17 {
		t.Fatalf("expected seventeen catalogue items, got %d", len(items))
	}
	experimental := 0
	verified := 0
	for _, item := range items {
		if item.Package.Installable() {
			if item.Package.Experimental() {
				experimental++
			}
			if item.Package.Review.Status == "verified" {
				verified++
			}
			if !item.Compatible || len(item.Actions) != 1 || item.Actions[0] != Install {
				t.Fatalf("reviewed package is not installable: %#v", item)
			}
			continue
		}
		if item.Compatible || len(item.Actions) != 0 || item.Verdict.State != StateCandidate {
			t.Fatalf("candidate became actionable: %#v", item)
		}
	}
	if experimental != 17 || verified != 0 {
		t.Fatalf("expected seventeen experimental and no universally verified packages, got %d and %d", experimental, verified)
	}
}

func TestServiceDeviceTestBadgeRequiresExactVersion(t *testing.T) {
	for _, version := range []string{"1.0.0", "1.1.0"} {
		t.Run(version, func(t *testing.T) {
			pkg := installablePackage()
			pkg.Version = version
			pkg.Review.Evidence = []manifest.Evidence{{
				Kind: "real-device-test", URL: "https://example.com/report", Tester: "Tester", Date: "2026-10-25",
				PackageVersion: "1.0.0", Firmware: "knulli", Architecture: "aarch64", Device: "trimui-smart-pro", Resolution: "1280x720", Result: "passed",
			}}
			service := &Service{
				index: catalog.Index{Packages: []catalog.Entry{{ID: pkg.ID, Package: pkg}}},
				manager: installer.Manager{Root: t.TempDir()}.WithPlatform(platform.Info{
					Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40",
					Dependencies: []string{"sdl2"}, Device: "trimui-smart-pro", Resolution: "1280x720",
				}),
			}
			items, err := service.Items(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			wantTested := version == "1.0.0"
			if len(items) != 1 || items[0].DeviceTested != wantTested {
				t.Fatalf("version %s: want tested=%v, got %#v", version, wantTested, items)
			}
			if !items[0].Compatible || items[0].Verdict.State != StateAvailable {
				t.Fatalf("version %s: package is not available: %#v", version, items[0])
			}
			assertActions(t, items[0].Actions, Install)
			if !wantTested && !hasReason(items[0].Verdict, ReasonReview, "Untested on this device; installation is allowed") {
				t.Fatalf("version %s: missing untested warning: %#v", version, items[0])
			}
		})
	}
}

func TestApprovedCandidateRemainsReadOnly(t *testing.T) {
	pkg := installablePackage()
	pkg.Review = manifest.Review{Status: "candidate", Approval: &manifest.Approval{Provenance: "community"}}
	pkg.Compatibility, pkg.Install = nil, nil
	verdict := assess(pkg, platform.Info{}, installer.Status{}, false)
	if verdict.State != StateCandidate || verdict.Message() != "Community approved; installation is blocked by technical review" {
		t.Fatalf("unexpected approved candidate state: %#v", verdict)
	}
	if len(verdict.Actions) != 0 {
		t.Fatal("approved candidate must remain read-only")
	}
}

func TestInstalledCandidateRetainsReviewReason(t *testing.T) {
	pkg := installablePackage()
	pkg.Review = manifest.Review{Status: "candidate", Approval: &manifest.Approval{Provenance: "community"}}
	pkg.Release, pkg.Compatibility, pkg.Install = nil, nil, nil
	verdict := assess(pkg, platform.Info{}, installer.Status{Installed: true, Healthy: true, Version: pkg.Version}, false)
	if verdict.Compatible(pkg) || verdict.Message() != "Community approved; installation is blocked by technical review" {
		t.Fatalf("installed candidate lost review reason: %#v", verdict)
	}
	assertActions(t, verdict.Actions, Uninstall)
}

func TestLatestKnulliMetadataAllowsOnlyExperimentalDeviceMatrix(t *testing.T) {
	root := t.TempDir()
	for name, value := range map[string]string{
		"etc/os-release":                      "NAME=Buildroot\nID=buildroot\nVERSION_ID=2025.02\nOS_NAME=\"knulli\"\nOS_VERSION=scarab\nOS_DATE=20260510\n",
		"usr/share/knulli/knulli.version":     "scarab 2026/08/19 16:06\n",
		"boot/boot/knulli.board":              "trimui-smart-pro\n",
		"sys/class/graphics/fb0/virtual_size": "1280,13107\n",
	} {
		host := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(host), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(host, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	index, err := catalogForTest()
	if err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(t.TempDir(), "index.json")
	if err := writeIndexForTest(index, indexPath); err != nil {
		t.Fatal(err)
	}
	detected := platform.Resolve(root)
	detected.Arch = "aarch64"
	detected.ABI = "linux-aarch64-glibc"
	detected.GLIBCVersion = "2.40"
	detected.Dependencies = []string{"sdl2", "sdl2-image", "sdl2-ttf", "sdl2-gfx", "libc", "libresolv", "libpthread", "python3", "python3.12", "pygame", "portmaster", "libm", "retroarch", "libretro-prboom", "libretro-mgba", "libretro-arduous"}
	if detected.Resolution != "" {
		t.Fatalf("corrupt framebuffer virtual size became compatible: %#v", detected)
	}
	detected = detected.WithCandidates(append([]platform.ResolutionCandidate{{Source: "SDL renderer output", Width: 1280, Height: 720}}, detected.ResolutionCandidates()...))
	service, err := Open(indexPath, installer.Manager{Root: root}.WithPlatform(detected))
	if err != nil {
		t.Fatal(err)
	}
	items, err := service.Items(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Package.Experimental() && !item.DeviceTested {
			if !item.Compatible || len(item.Actions) != 1 || item.Verdict.State != StateAvailable || !hasReason(item.Verdict, ReasonReview, "Untested on this device; installation is allowed") || !hasReason(item.Verdict, ReasonReview, "/etc/os-release:OS_NAME") || !hasReason(item.Verdict, ReasonReview, "source=SDL renderer output") {
				t.Fatalf("latest Knulli experimental decision is wrong: %#v", item)
			}
		}
	}
}

func TestPackagedAppsAreAvailableOnUntestedAndUnknownDevices(t *testing.T) {
	index, err := catalogForTest()
	if err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(t.TempDir(), "index.json")
	if err := writeIndexForTest(index, indexPath); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, device, resolution string }{
		{"MagicX", "magicx-zero-28", "640x480"},
		{"unlisted small display", "new-board", "320x240"},
		{"unlisted large display", "new-board", "1920x1080"},
		{"unknown", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			detected := platform.Info{Firmware: "knulli", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "sdl2-gfx", "libc", "libresolv", "libpthread", "python3", "python3.12", "pygame", "portmaster", "libm", "retroarch", "libretro-prboom", "libretro-mgba", "libretro-arduous"}, Device: test.device, Resolution: test.resolution}
			service, err := Open(indexPath, installer.Manager{Root: t.TempDir()}.WithPlatform(detected))
			if err != nil {
				t.Fatal(err)
			}
			items, err := service.Items(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if !item.Package.Installable() {
					continue
				}
				if !item.Compatible || item.DeviceTested || !hasReason(item.Verdict, ReasonReview, "Untested on this device") {
					t.Fatalf("packaged app blocked or missing warning: %#v", item)
				}
				assertActions(t, item.Actions, Install)
			}
		})
	}
}

func TestVerdictActionsReflectInstallStateAndHealth(t *testing.T) {
	pkg := installablePackage()
	current := platform.Info{Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", Dependencies: []string{"sdl2"}, Device: "unlisted-board", Resolution: "320x240"}
	assertActions(t, assess(pkg, current, installer.Status{}, false).Actions, Install)
	assertActions(t, assess(pkg, current, installer.Status{}, true).Actions, Adopt)
	status := installer.Status{Installed: true, Version: pkg.Version, Healthy: true}
	assertActions(t, assess(pkg, current, status, false).Actions, Uninstall, Repair)
	status.Healthy = false
	assertActions(t, assess(pkg, current, status, false).Actions, Uninstall, Repair)
	status.Version = "0.9.0"
	assertActions(t, assess(pkg, current, status, false).Actions, Update, Uninstall, Repair)
	status.Version = pkg.Version
	incompatible := platform.Info{Firmware: "other", Arch: "aarch64", Device: "trimui-smart-pro", Resolution: "1280x720"}
	verdict := assess(pkg, incompatible, status, false)
	assertActions(t, verdict.Actions, Uninstall)
	if verdict.Compatible(pkg) {
		t.Fatal("installed package became compatible after the platform rejected it")
	}
}

func TestRecoveryStateRefinesVerdictActions(t *testing.T) {
	pkg := installablePackage()
	current := platform.Info{Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", Dependencies: []string{"sdl2"}, Device: "trimui-smart-pro", Resolution: "1280x720"}
	item := Item{Package: pkg, Compatible: true, PreExisting: true, Verdict: assess(pkg, current, installer.Status{}, true)}
	assertActions(t, actions(item), Adopt)
	item.RecoveryAllowed = true
	assertActions(t, actions(item), Adopt, ForceReinstall)
	item.RecoveryActive = true
	assertActions(t, actions(item))
}

func hasReason(verdict Verdict, kind ReasonKind, fragment string) bool {
	for _, reason := range verdict.Reasons {
		if reason.Kind == kind && strings.Contains(reason.Detail, fragment) {
			return true
		}
	}
	return false
}

func TestRetryTargetsRemainBoundToOriginatingOperation(t *testing.T) {
	pkg := installablePackage()
	tests := []struct {
		name  string
		item  Item
		retry Action
		want  Action
	}{
		{name: "fresh install absent", item: Item{Package: pkg, Compatible: true}, retry: Install, want: Install},
		{name: "manage external", item: Item{Package: pkg, Compatible: true, PreExisting: true}, retry: Adopt, want: Adopt},
		{name: "manage cannot target absent", item: Item{Package: pkg, Compatible: true}, retry: Adopt},
		{name: "update managed old version", item: Item{Package: pkg, Compatible: true, Installed: true, InstalledVersion: "0.9.0"}, retry: Update, want: Update},
		{name: "repair managed", item: Item{Package: pkg, Compatible: true, Installed: true, InstalledVersion: pkg.Version}, retry: Repair, want: Repair},
		{name: "force external", item: Item{Package: pkg, Compatible: true, PreExisting: true}, retry: ForceReinstall, want: ForceReinstall},
		{name: "uninstall managed", item: Item{Package: pkg, Installed: true}, retry: Uninstall, want: Uninstall},
		{name: "compatibility still blocks retry", item: Item{Package: pkg}, retry: Install},
		{name: "stale fresh transaction retries install", item: Item{Package: pkg, Compatible: true, PreExisting: true, RecoveryReason: "Interrupted package transaction"}, retry: Install, want: Install},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := validRetryAction(test.item, test.retry); got != test.want {
				t.Fatalf("retry target = %q, want %q", got, test.want)
			}
		})
	}
}

func TestPersistedRetryRevalidatesAbsentAndExternalInstallTypes(t *testing.T) {
	root := t.TempDir()
	log, err := diagnostics.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	pkg := installablePackage()
	manager := installer.Manager{Root: root, Diagnostics: log}.WithPlatform(platform.Info{
		Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", Dependencies: []string{"sdl2"}, Device: "trimui-smart-pro", Resolution: "1280x720",
	})
	service := &Service{index: catalog.Index{Packages: []catalog.Entry{{ID: pkg.ID, Package: pkg}}}, manager: manager}
	failedInstall := installer.LifecycleState{PackageID: pkg.ID, RequestedOperation: string(Install), DetectedInstallType: "absent", RetryTarget: string(Install), Failure: "download release: SHA-256 mismatch"}
	if err := manager.RecordLifecycle(failedInstall); err != nil {
		t.Fatal(err)
	}
	items, err := service.Items(context.Background())
	if err != nil || len(items) != 1 || items[0].PreExisting || items[0].RetryAction != Install || len(items[0].Actions) == 0 || items[0].Actions[0] != Install {
		t.Fatalf("failed fresh install did not retry install: %#v, %v", items, err)
	}

	destination := filepath.Join(root, "userdata/roms/ports/test")
	if err := os.MkdirAll(destination, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destination, "run.sh"), []byte("external"), 0755); err != nil {
		t.Fatal(err)
	}
	failedManage := installer.LifecycleState{PackageID: pkg.ID, RequestedOperation: string(Adopt), DetectedInstallType: "external", RetryTarget: string(Adopt), Failure: "unexpected adoption error"}
	if err := manager.RecordLifecycle(failedManage); err != nil {
		t.Fatal(err)
	}
	restarted := &Service{index: service.index, manager: manager}
	items, err = restarted.Items(context.Background())
	if err != nil || !items[0].PreExisting || items[0].RetryAction != Adopt || items[0].Actions[0] != Adopt {
		t.Fatalf("failed management did not survive restart: %#v, %v", items, err)
	}
	if err := os.RemoveAll(destination); err != nil {
		t.Fatal(err)
	}
	items, err = restarted.Items(context.Background())
	if err != nil || items[0].RetryAction != "" || len(items[0].Actions) != 1 || items[0].Actions[0] != Install {
		t.Fatalf("absent copy retained adoption retry: %#v, %v", items, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "userdata/system/logs/knulli-app-store.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`event=lifecycle_state`, `package="org.example.test"`, `requested_operation="install"`, `detected_install_type="absent"`, `selected_retry_target="install"`, `health_reason=""`} {
		if !strings.Contains(string(data), field) {
			t.Fatalf("structured lifecycle log lacks %s: %s", field, data)
		}
	}
}

func TestOnlyRecoverableAdoptionFailuresAllowForceReinstall(t *testing.T) {
	for _, test := range []struct {
		err     error
		allowed bool
	}{
		{err: &installer.AdoptionConflictError{Path: "/userdata/roms/tools/demo/run.sh"}, allowed: true},
		{err: errors.New("download release: SHA-256 mismatch"), allowed: false},
		{err: errors.New("compatibility failed field=architecture"), allowed: false},
		{err: errors.New("not enough free space"), allowed: false},
		{err: errors.New("archive path escapes destination"), allowed: false},
		{err: errors.New("catalogue signature is invalid"), allowed: false},
	} {
		if got := recoverableAdoptionFailure(test.err); got != test.allowed {
			t.Fatalf("recoverableAdoptionFailure(%q) = %v, want %v", test.err, got, test.allowed)
		}
	}
}

func TestDirectoryOnlyDestinationDoesNotRetryManageExisting(t *testing.T) {
	root := t.TempDir()
	log, err := diagnostics.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	pkg := installablePackage()
	manager := installer.Manager{Root: root, Diagnostics: log}.WithPlatform(platform.Info{
		Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", Dependencies: []string{"sdl2"}, Device: "trimui-smart-pro", Resolution: "1280x720",
	})
	// A rolled-back write leaves the destination directory tree behind with no
	// files, which adoption reports as "no external installation was found".
	if err := os.MkdirAll(filepath.Join(root, "userdata/roms/ports/test/icons"), 0755); err != nil {
		t.Fatal(err)
	}
	failedManage := installer.LifecycleState{PackageID: pkg.ID, RequestedOperation: string(Adopt), DetectedInstallType: "external", RetryTarget: string(Adopt), Failure: "no external installation was found; use Install"}
	if err := manager.RecordLifecycle(failedManage); err != nil {
		t.Fatal(err)
	}
	service := &Service{index: catalog.Index{Packages: []catalog.Entry{{ID: pkg.ID, Package: pkg}}}, manager: manager}
	items, err := service.Items(context.Background())
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %#v, %v", items, err)
	}
	if items[0].PreExisting || items[0].RecoveryReason != "" || items[0].RetryAction != "" {
		t.Fatalf("directory skeleton kept external recovery state: %#v", items[0])
	}
	assertActions(t, items[0].Actions, Install)
}

func TestExecuteInstallOnUnknownDeviceFailureAndUninstall(t *testing.T) {
	root := t.TempDir()
	asset := testZip(t, map[string]string{"run.sh": "#!/bin/sh\n"})
	digest := sha256.Sum256(asset)
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Length", strconv.Itoa(len(asset)))
		_, _ = writer.Write(asset)
	}))
	defer server.Close()
	client := server.Client()
	client.Transport = testRewriteTransport{base: client.Transport, host: strings.TrimPrefix(server.URL, "https://")}
	log, err := diagnostics.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	pkg := installablePackage()
	pkg.Release.SHA256 = hex.EncodeToString(digest[:])
	pkg.Release.Size = int64(len(asset))
	pkg.Release.InstalledSize = int64(len("#!/bin/sh\n"))
	manager := installer.Manager{Root: root, Client: client, Diagnostics: log}.WithPlatform(platform.Info{
		Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", Dependencies: []string{"sdl2"},
	})
	service := &Service{index: catalog.Index{Packages: []catalog.Entry{{ID: pkg.ID, Package: pkg}}}, manager: manager}
	var progress []string
	if err := service.Execute(context.Background(), pkg.ID, Install, func(message string) { progress = append(progress, message) }); err != nil {
		t.Fatalf("install through Execute: %v", err)
	}
	for _, phase := range []string{"Preparing ", "Downloading: 0%", "Downloading: 100%", "Verifying release", "Extracting release", "Installing files: 100%", "Finalizing installation"} {
		if !strings.Contains(strings.Join(progress, "\n"), phase) {
			t.Fatalf("install progress omitted %q: %v", phase, progress)
		}
	}
	if !strings.Contains(progress[len(progress)-1], "completed") {
		t.Fatalf("install progress did not consume returned outcome: %v", progress)
	}
	incompatibleManager := manager.WithPlatform(platform.Info{Firmware: "other", Arch: "aarch64", Device: "trimui-smart-pro", Resolution: "1280x720"})
	incompatibleService := &Service{index: service.index, manager: incompatibleManager}
	items, err := incompatibleService.Items(context.Background())
	if err != nil || len(items) != 1 || items[0].Compatible || !items[0].Verdict.HasReason(ReasonPlatform) {
		t.Fatalf("installed platform failure lost its typed verdict: %#v, %v", items, err)
	}
	assertActions(t, items[0].Actions, Uninstall)

	broken := pkg
	broken.Release = &manifest.Release{}
	*broken.Release = *pkg.Release
	broken.Version = "2.0.0"
	broken.Release.SHA256 = strings.Repeat("0", 64)
	service.index.Packages[0].Package = broken
	progress = nil
	if err := service.Execute(context.Background(), pkg.ID, Update, func(message string) { progress = append(progress, message) }); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("update failure through Execute = %v", err)
	}
	if progress[len(progress)-1] != "Verifying release" {
		t.Fatalf("failed verification advanced progress: %v", progress)
	}
	service.index.Packages[0].Package = pkg
	if err := service.Execute(context.Background(), pkg.ID, Uninstall, func(string) {}); err != nil {
		t.Fatalf("uninstall through Execute: %v", err)
	}
}

type testRewriteTransport struct {
	base http.RoundTripper
	host string
}

func (transport testRewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme = "https"
	clone.URL.Host = transport.host
	clone.Host = transport.host
	return transport.base.RoundTrip(clone)
}

func testZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, body := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		header.SetMode(0755)
		entry, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestSessionRefreshesGameListOnceOnExit(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var reloads atomic.Int32
			reload := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/reloadgames" {
					t.Errorf("unexpected reload: %s %s", r.Method, r.URL.Path)
				}
				reloads.Add(1)
				w.WriteHeader(status)
			}))
			defer reload.Close()
			asset := testZip(t, map[string]string{"run.sh": "#!/bin/sh\n"})
			digest := sha256.Sum256(asset)
			var failDownload atomic.Bool
			failDownload.Store(true)
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if failDownload.Load() {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(asset)))
				_, _ = w.Write(asset)
			}))
			defer server.Close()
			client := server.Client()
			client.Transport = testRewriteTransport{base: client.Transport, host: strings.TrimPrefix(server.URL, "https://")}
			pkg := installablePackage()
			pkg.Release.SHA256 = hex.EncodeToString(digest[:])
			pkg.Release.Size = int64(len(asset))
			pkg.Release.InstalledSize = int64(len("#!/bin/sh\n"))
			pkg.Install.Menu = &manifest.Menu{Gamelist: "/userdata/roms/ports/gamelist.xml", Path: "./test/run.sh", Name: "Test"}
			pkg.Install.AllowedWritePaths = append(pkg.Install.AllowedWritePaths, pkg.Install.Menu.Gamelist)
			canonical, err := manifest.Canonical(pkg)
			if err != nil {
				t.Fatal(err)
			}
			manifestDigest := sha256.Sum256(canonical)
			index := catalog.Index{Schema: catalog.IndexSchemaV1, Packages: []catalog.Entry{{ID: pkg.ID, Package: pkg, ManifestSHA256: hex.EncodeToString(manifestDigest[:])}}}
			path := filepath.Join(t.TempDir(), "index.json")
			if err := writeIndexForTest(index, path); err != nil {
				t.Fatal(err)
			}
			manager := installer.Manager{Root: t.TempDir(), Client: client, RefreshURL: reload.URL + "/reloadgames"}.WithPlatform(platform.Info{
				Firmware: "knulli", Version: "2026.05", Arch: "aarch64", ABI: "linux-aarch64-glibc", Dependencies: []string{"sdl2"},
			})
			service, err := Open(path, manager)
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := service.FlushGameListRefresh(ctx); err != nil || reloads.Load() != 0 {
				t.Fatalf("idle session requested a reload: %d, %v", reloads.Load(), err)
			}
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			if err := service.Execute(cancelled, pkg.ID, Install, func(string) {}); err == nil {
				t.Fatal("cancelled install succeeded")
			}
			if err := service.FlushGameListRefresh(ctx); err != nil || reloads.Load() != 0 {
				t.Fatalf("cancelled session requested a reload: %d, %v", reloads.Load(), err)
			}
			if err := service.Execute(ctx, pkg.ID, Install, func(string) {}); err == nil {
				t.Fatal("failed download succeeded")
			}
			if err := service.FlushGameListRefresh(ctx); err != nil || reloads.Load() != 0 {
				t.Fatalf("failed session requested a reload: %d, %v", reloads.Load(), err)
			}
			failDownload.Store(false)
			for _, action := range []Action{Install, Repair, Uninstall, Install} {
				if err := service.Execute(ctx, pkg.ID, action, func(string) {}); err != nil {
					t.Fatalf("%s: %v", action, err)
				}
				if reloads.Load() != 0 {
					t.Fatalf("reload requested before exit after %s", action)
				}
			}
			err = service.FlushGameListRefresh(ctx)
			if (err != nil) != (status == http.StatusInternalServerError) || reloads.Load() != 1 {
				t.Fatalf("exit reload: count=%d err=%v", reloads.Load(), err)
			}
			if err := service.FlushGameListRefresh(ctx); err != nil || reloads.Load() != 1 {
				t.Fatalf("duplicate exit reload: count=%d err=%v", reloads.Load(), err)
			}
			items, err := service.Items(ctx)
			if err != nil || len(items) != 1 || !items[0].Installed || !items[0].Healthy {
				t.Fatalf("reload result changed committed installation: %#v, %v", items, err)
			}
		})
	}
}

func TestCompletionMessageReportsRefreshOrRestartPrecisely(t *testing.T) {
	if got := completionMessage(Uninstall, installer.OperationOutcome{GameListRefreshAccepted: true}); got != "Uninstall completed; game list refresh requested" {
		t.Fatalf("refresh message = %q", got)
	}
	if got := completionMessage(Adopt, installer.OperationOutcome{RestartRequired: true}); got != "Manage existing install completed; restart required to update game list" {
		t.Fatalf("restart message = %q", got)
	}
	if got := completionMessage(Install, installer.OperationOutcome{GameListChanged: true}); got != "Install completed; game list refresh on exit" {
		t.Fatalf("deferred refresh message = %q", got)
	}
}

func TestStoreChecksBeforeUpdatingAndRequiresRestart(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"Knulli App Store.sh": "launcher", "images/Knulli App Store.png": "icon",
		"knulli-app-store/knulli-app": "CLI", "knulli-app-store/knulli-app-ui": "UI",
		"knulli-app-store/catalog-index.json": "catalogue", "knulli-app-store/catalog-index.json.sig": "signature", "knulli-app-store/README.txt": "readme",
	}
	asset := testZip(t, files)
	digest := sha256.Sum256(asset)
	var broken atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/repos/jellydn/knulli-app-store/releases" {
			io.WriteString(w, `[{"tag_name":"v2","assets":[{"name":"knulli-app-store-knulli-aarch64-glibc-sdl2-experimental-v2.zip","browser_download_url":"https://github.com/jellydn/knulli-app-store/releases/download/v2/knulli-app-store-knulli-aarch64-glibc-sdl2-experimental-v2.zip","size":`+strconv.Itoa(len(asset))+`,"digest":"sha256:`+hex.EncodeToString(digest[:])+`"}]}]`)
			return
		}
		w.Write(asset)
	}))
	defer server.Close()
	client := server.Client()
	client.Transport = testRewriteTransport{base: client.Transport, host: strings.TrimPrefix(server.URL, "https://")}
	service := &Service{manager: installer.Manager{Root: root, Client: client}}
	service.EnableSelfUpdate("v1", "trimui-smart-pro")
	ctx := context.Background()
	items, err := service.Items(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("Store item: %#v, %v", items, err)
	}
	assertActions(t, items[0].Actions, CheckUpdate)
	if err := service.Execute(ctx, StoreID, Update, func(string) {}); err == nil {
		t.Fatal("update allowed without a release check")
	}
	if err := service.Execute(ctx, StoreID, CheckUpdate, func(string) {}); err != nil {
		t.Fatal(err)
	}
	items, err = service.Items(ctx)
	if err != nil || items[0].Package.Version != "v2" {
		t.Fatalf("update offer: %#v, %v", items, err)
	}
	assertActions(t, items[0].Actions, Update, CheckUpdate)
	if _, err := os.Stat(filepath.Join(root, installer.StoreDirectory, "knulli-app-ui")); !os.IsNotExist(err) {
		t.Fatal("checking releases wrote Store files")
	}
	broken.Store(true)
	if err := service.Execute(ctx, StoreID, CheckUpdate, func(string) {}); err == nil {
		t.Fatal("failed check reported success")
	}
	items, err = service.Items(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertActions(t, items[0].Actions, CheckUpdate)
	broken.Store(false)
	if err := service.Execute(ctx, StoreID, CheckUpdate, func(string) {}); err != nil {
		t.Fatal(err)
	}
	message := ""
	if err := service.Execute(ctx, StoreID, Update, func(value string) { message = value }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "exit and reopen") {
		t.Fatalf("missing restart instruction: %q", message)
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(root, "userdata/roms/ports", name))
		if err != nil || string(got) != want {
			t.Fatalf("updated %s = %q, %v", name, got, err)
		}
	}
	items, err = service.Items(ctx)
	if err != nil || len(items[0].Actions) != 0 || !strings.Contains(items[0].Package.Summary, "Exit and reopen") {
		t.Fatalf("updated Store permits another operation before restart: %#v, %v", items, err)
	}
}

func TestOpenRecoversStoreCatalogueBeforeLoadingIt(t *testing.T) {
	root := t.TempDir()
	manager := installer.Manager{Root: root}
	if err := manager.RecoverTransactions(); err != nil {
		t.Fatal(err)
	}
	index, err := catalogForTest()
	if err != nil {
		t.Fatal(err)
	}
	virtual := installer.StoreDirectory + "/catalog-index.json"
	indexPath := filepath.Join(root, virtual)
	if err := os.MkdirAll(filepath.Dir(indexPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeIndexForTest(index, indexPath); err != nil {
		t.Fatal(err)
	}
	guard, err := safefs.NewGuard(root, []string{installer.StoreDirectory})
	if err != nil {
		t.Fatal(err)
	}
	transaction, err := safefs.Begin(guard, filepath.Join(root, manifest.ManagerStatePath))
	if err != nil {
		t.Fatal(err)
	}
	if err := transaction.Write(virtual, []byte("interrupted invalid catalogue"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(indexPath, manager); err != nil {
		t.Fatalf("startup tried to parse the interrupted catalogue before recovery: %v", err)
	}
}

func assertActions(t *testing.T, got []Action, wanted ...Action) {
	t.Helper()
	if len(got) != len(wanted) {
		t.Fatalf("actions = %v, wanted %v", got, wanted)
	}
	for index := range got {
		if got[index] != wanted[index] {
			t.Fatalf("actions = %v, wanted %v", got, wanted)
		}
	}
}
