package installer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	storearchive "github.com/jellydn/knulli-app-store/internal/archive"
	"github.com/jellydn/knulli-app-store/internal/diagnostics"
	"github.com/jellydn/knulli-app-store/internal/manifest"
	"github.com/jellydn/knulli-app-store/internal/platform"
	"github.com/jellydn/knulli-app-store/internal/safefs"
)

func TestApplyReportsMeasuredProgressBeforeDownloadFinishes(t *testing.T) {
	asset := zipBytes(t, map[string]string{"launch.sh": "launcher", "data": strings.Repeat("x", 90_000), "config.ini": "defaults"})
	for _, mode := range []string{"known-size", "chunked", "cancelled", "cancelled-at-completion", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			releaseDownload := make(chan struct{})
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "known-size" || mode == "cancelled-at-completion" {
					w.Header().Set("Content-Length", strconv.Itoa(len(asset)))
				}
				_, _ = w.Write(asset[:len(asset)/3])
				w.(http.Flusher).Flush()
				select {
				case <-releaseDownload:
				case <-r.Context().Done():
					return
				}
				if mode != "truncated" {
					_, _ = w.Write(asset[len(asset)/3:])
				}
			}))
			defer server.Close()
			root := t.TempDir()
			pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
			var messages []string
			released := false
			manager := Manager{Root: root, Client: rewriteClient(t, server), Progress: func(message string) {
				messages = append(messages, message)
				if message == "Downloading: 33%" && !released {
					released = true
					if mode == "cancelled" {
						cancel()
					}
					close(releaseDownload)
				}
				if mode == "cancelled-at-completion" && message == "Downloading: 100%" {
					cancel()
				}
			}}.WithPlatform(testPlatform())
			_, err := manager.Apply(ctx, OpInstall, pkg)
			if !released {
				t.Fatalf("no measured progress while download was waiting: %v, %v", messages, err)
			}
			if mode == "cancelled" || mode == "cancelled-at-completion" || mode == "truncated" {
				if err == nil {
					t.Fatal("incomplete download succeeded")
				}
				if mode != "truncated" && !errors.Is(err, context.Canceled) {
					t.Fatalf("expected download cancellation, got %v", err)
				}
				if strings.Contains(strings.Join(messages, "\n"), "Extracting") {
					t.Fatalf("incomplete download advanced to extraction: %v", messages)
				}
				if _, err := os.Stat(filepath.Join(root, "userdata/roms/tools/demo/launch.sh")); !os.IsNotExist(err) {
					t.Fatalf("incomplete download changed destination: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"Preparing installation", "Downloading: 0%", "Downloading: 33%", "Downloading: 100%", "Verifying release", "Extracting release", "Installing files: 0% (0/3)", "Installing files: 33% (1/3)", "Installing files: 66% (2/3)", "Installing files: 100% (3/3)", "Finalizing installation"}
			for _, message := range messages {
				if len(want) > 0 && message == want[0] {
					want = want[1:]
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing or out-of-order progress %v in %v", want, messages)
			}
			status, err := manager.Status(pkg.ID)
			if err != nil || !status.Healthy {
				t.Fatalf("install was not healthy: %#v, %v", status, err)
			}
		})
	}
}

func TestGrainBrickLifecycleKeepsUserSoundData(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.etrnliam.grainbrick.json")
	if err != nil {
		t.Fatal(err)
	}
	// Exact Beta 2.0 launcher; a stub interpreter checks relocation without running the app.
	launcher := `#!/bin/sh
# GrainBrick BETA 2.0, isolated from earlier installs
APPDIR="/userdata/roms/ports/grainbrick-beta2"
if [ ! -f "$APPDIR/main.py" ]; then
  echo "GrainBrick BETA 2.0 not installed: $APPDIR/main.py" >&2
  exit 1
fi
cd "$APPDIR" || exit 1
export PYTHONPATH="$APPDIR/_vendor:$APPDIR${PYTHONPATH:+:$PYTHONPATH}"
exec python3 "$APPDIR/main.py" > "$APPDIR/grainbrick.log" 2>&1
`
	files := map[string]string{
		"GrainBrick BETA 2.0.sh":                 launcher,
		"grainbrick-beta2/main.py":               "application, never executed",
		"grainbrick-beta2/settings.json":         "default settings",
		"grainbrick-beta2/tempo_settings.json":   "default tempo",
		"grainbrick-beta2/sample_meta.json":      "default sample metadata",
		"grainbrick-beta2/harmony_samples.json":  "default harmony",
		"grainbrick-beta2/projects/AMBIENT.json": "demo project",
		"grainbrick-beta2/samples/demo.wav":      "demo sample",
	}
	asset := zipBytes(t, files)
	server := serveAsset(t, asset)
	defer server.Close()
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	detected := testPlatform()
	detected.GLIBCVersion = "2.38"
	detected.Dependencies = append(detected.Dependencies, "python3", "python3.12", "pygame", "libm")
	root := filepath.Join(t.TempDir(), "root with spaces")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(detected)
	base := "userdata/roms/ports/GrainBrick/"
	writeRootFile(t, root, "userdata/roms/ports/grainbrick-beta2/main.py", "manual installation")
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	assertContains(t, root, base+"GrainBrick BETA 2.0.sh", `APPDIR="${0%/*}/grainbrick-beta2"`)
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "python3"), []byte("#!/bin/sh\nexit 99\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "python3.12"), []byte("#!/bin/sh\nprintf '%s\\n' \"$PWD\" \"$1\" \"$PYTHONPATH\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), "sh", filepath.Join(root, base, "GrainBrick BETA 2.0.sh"))
	command.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "PYTHONPATH=")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("launcher failed: %s, %v", output, err)
	}
	appdir := filepath.Join(root, base, "grainbrick-beta2")
	wantLog := appdir + "\n" + appdir + "/main.py\n" + appdir + "/_vendor:" + appdir + "\n"
	assertRootFile(t, root, base+"grainbrick-beta2/grainbrick.log", wantLog)
	assertContains(t, root, "userdata/roms/ports/gamelist.xml", "./GrainBrick/GrainBrick BETA 2.0.sh")
	for file := range files {
		if file != "GrainBrick BETA 2.0.sh" && file != "grainbrick-beta2/main.py" {
			writeRootFile(t, root, base+file, "user data: "+file)
		}
	}
	writeRootFile(t, root, base+"grainbrick-beta2/recordings/session.wav", "my recording")
	writeRootFile(t, root, base+"grainbrick-beta2/main.py", "damaged code")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, base+"grainbrick-beta2/main.py", files["grainbrick-beta2/main.py"])
	assertRootFile(t, root, base+"grainbrick-beta2/grainbrick.log", wantLog)
	status, err := manager.Status(pkg.ID)
	if err != nil || !status.Healthy {
		t.Fatalf("repaired app is not healthy: %#v, %v", status, err)
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	for file := range files {
		if file != "GrainBrick BETA 2.0.sh" && file != "grainbrick-beta2/main.py" {
			assertRootFile(t, root, base+file, "user data: "+file)
		} else {
			assertMissing(t, root, base+file)
		}
	}
	assertRootFile(t, root, base+"grainbrick-beta2/recordings/session.wav", "my recording")
	assertRootFile(t, root, base+"grainbrick-beta2/grainbrick.log", wantLog)
	assertRootFile(t, root, "userdata/roms/ports/grainbrick-beta2/main.py", "manual installation")
	data, err := os.ReadFile(filepath.Join(root, "userdata/roms/ports/gamelist.xml"))
	if err != nil || bytes.Contains(data, []byte("./GrainBrick/GrainBrick BETA 2.0.sh")) {
		t.Fatalf("removed menu entry remains: %s, %v", data, err)
	}
}

func TestTwillStudioLifecycleKeepsSongsAndManualInstall(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.liminalkid.twillstudio.json")
	if err != nil {
		t.Fatal(err)
	}
	// The launcher is not run: the real one writes CPU governor sysfs files.
	files := map[string]string{
		"Twill Studio.sh":                  "#!/bin/bash\ncd \"$(dirname \"$0\")/twill\" || exit 1\n",
		"twill/twill.aarch64":              "application, never executed",
		"twill/README.txt":                 "readme",
		"twill/licenses/LICENSE.twill.txt": "GPL-3.0",
	}
	asset := zipBytes(t, files)
	server := serveAsset(t, asset)
	defer server.Close()
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	detected := testPlatform()
	detected.Dependencies = append(detected.Dependencies, "libm")
	root := t.TempDir()
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(detected)
	base := "userdata/roms/ports/TwillStudio/"
	writeRootFile(t, root, "userdata/roms/ports/twill/projects/manual.twill", "manual installation song")
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	assertContains(t, root, "userdata/roms/ports/gamelist.xml", "./TwillStudio/Twill Studio.sh")
	userData := map[string]string{
		"twill/log.txt":                  "last run",
		"twill/projects/autosave.twill":  "my song",
		"twill/samples/kick.wav":         "my sample",
		"twill/renders/song/stem-01.wav": "my render",
	}
	for file, body := range userData {
		writeRootFile(t, root, base+file, body)
	}
	writeRootFile(t, root, base+"twill/twill.aarch64", "damaged code")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, base+"twill/twill.aarch64", files["twill/twill.aarch64"])
	if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("repaired app is not healthy: %#v, %v", status, err)
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	for file := range files {
		assertMissing(t, root, base+file)
	}
	for file, body := range userData {
		assertRootFile(t, root, base+file, body)
	}
	assertRootFile(t, root, "userdata/roms/ports/twill/projects/manual.twill", "manual installation song")
	data, err := os.ReadFile(filepath.Join(root, "userdata/roms/ports/gamelist.xml"))
	if err != nil || bytes.Contains(data, []byte("./TwillStudio/Twill Studio.sh")) {
		t.Fatalf("removed menu entry remains: %s, %v", data, err)
	}
}

func TestPokeDaisyLifecycleKeepsRomsSavesAndSettings(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/com.pokedaisy.pokedaisy.json")
	if err != nil {
		t.Fatal(err)
	}
	// The launcher is not run: on CrossMix it rewrites CPU governor sysfs files.
	files := map[string]string{
		"pokedaisy-linux-aarch64/launch.sh":                 "#!/bin/sh\ncd \"$(dirname \"$0\")\"\n",
		"pokedaisy-linux-aarch64/pokedaisy-linux":           "frontend, never executed",
		"pokedaisy-linux-aarch64/pokedaisy_gba_libretro.so": "core, never loaded",
		"pokedaisy-linux-aarch64/icon.png":                  "icon",
		"pokedaisy-linux-aarch64/LICENSE":                   "GPL-3.0",
	}
	asset := zipBytes(t, files)
	server := serveAsset(t, asset)
	defer server.Close()
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	detected := testPlatform()
	detected.Dependencies = append(detected.Dependencies, "libm")
	root := t.TempDir()
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(detected)
	base := "userdata/roms/ports/PokeDaisy/"
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	assertContains(t, root, "userdata/roms/ports/gamelist.xml", "./PokeDaisy/launch.sh")
	userData := map[string]string{
		"roms/my-hack.gba":                       "user ROM",
		"saves/my-hack.gba.sav":                  "battery save",
		"saves/pokedaisy/settings.ini":           "companion settings",
		"saves/pokedaisy-backups/my-hack.gba.01": "save backup",
		"states/my-hack.armgba.ss":               "save state",
		"host.ini":                               "hotkeys",
		"steamgriddb-key.txt":                    "user key",
	}
	for file, body := range userData {
		writeRootFile(t, root, base+file, body)
	}
	writeRootFile(t, root, base+"pokedaisy-linux", "damaged code")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, base+"pokedaisy-linux", files["pokedaisy-linux-aarch64/pokedaisy-linux"])
	if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("repaired app is not healthy: %#v, %v", status, err)
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	for file := range files {
		assertMissing(t, root, base+strings.TrimPrefix(file, "pokedaisy-linux-aarch64/"))
	}
	for file, body := range userData {
		assertRootFile(t, root, base+file, body)
	}
	data, err := os.ReadFile(filepath.Join(root, "userdata/roms/ports/gamelist.xml"))
	if err != nil || bytes.Contains(data, []byte("./PokeDaisy/launch.sh")) {
		t.Fatalf("removed menu entry remains: %s, %v", data, err)
	}
}

func TestZitchPrivateLauncherAndLifecycleKeepAccountsAndGames(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.itchio.zitch.json")
	if err != nil {
		t.Fatal(err)
	}
	// Exercise directory selection without running PortMaster, butler or games.
	header := "#!/bin/bash\ndirectory=wrong\nunset SCRIPT_DIR\n"
	before := "GAMEDIR=\"/$directory/ports/zitch\""
	after := "GAMEDIR=\"$(dirname \"$0\")/zitch\"  "
	footer := "\ntest -f \"$GAMEDIR/zitch.aarch64\" || exit 1\nprintf '%s' \"$GAMEDIR\"\n"
	asset := zipBytes(t, map[string]string{
		"itch.io.sh":           header + before + footer,
		"zitch/zitch.aarch64":  "frontend, never executed",
		"zitch/butler":         "butler, never executed",
		"zitch/love":           "love, never executed",
		"zitch/screenshot.png": "menu image",
		"zitch/home/settings":  "defaults",
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	pkg.Install.BinaryPatches[0].Offset = int64(len(header))
	digest := sha256.Sum256([]byte(header + after + footer))
	pkg.Install.BinaryPatches[0].SHA256 = hex.EncodeToString(digest[:])
	root := filepath.Join(t.TempDir(), "root with spaces")
	if err := os.Mkdir(root, 0755); err != nil {
		t.Fatal(err)
	}
	detected := testPlatform()
	detected.GLIBCVersion = "2.38"
	detected.Dependencies = append(detected.Dependencies, "portmaster", "libresolv", "libpthread")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(detected)
	for _, operation := range []Op{OpInstall, OpRepair} {
		if _, err := manager.Apply(context.Background(), operation, pkg); err != nil {
			t.Fatal(err)
		}
		launcher := filepath.Join(root, "userdata/roms/ports/Zitch/itch.io.sh")
		output, err := exec.Command("bash", launcher).CombinedOutput()
		want := filepath.Join(root, "userdata/roms/ports/Zitch/zitch")
		if err != nil || string(output) != want {
			t.Fatalf("launcher: got %q, want %q, err %v", output, want, err)
		}
		assertContains(t, root, "userdata/roms/ports/gamelist.xml", "./Zitch/zitch/screenshot.png")
		if operation == OpRepair {
			assertRootFile(t, root, "userdata/roms/ports/Zitch/zitch/home/settings", "my account")
			assertRootFile(t, root, "userdata/roms/ports/Zitch/zitch/home/game/save", "my save")
		}
		writeRootFile(t, root, "userdata/roms/ports/Zitch/zitch/home/settings", "my account")
		writeRootFile(t, root, "userdata/roms/ports/Zitch/zitch/home/game/save", "my save")
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, root, "userdata/roms/ports/Zitch/itch.io.sh")
	assertRootFile(t, root, "userdata/roms/ports/Zitch/zitch/home/settings", "my account")
	assertRootFile(t, root, "userdata/roms/ports/Zitch/zitch/home/game/save", "my save")
}

func TestFreedoomLifecycleKeepsSavesAndOtherInstallations(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.freedoom.freedoom.json")
	if err != nil {
		t.Fatal(err)
	}
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"freedoom-0.13.0/freedoom1.wad": {body: "phase one fixture, never executed", mode: 0644},
		"freedoom-0.13.0/freedoom2.wad": {body: "phase two fixture, never executed", mode: 0644},
		"freedoom-0.13.0/COPYING.txt":   {body: "license fixture", mode: 0644},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/prboom/gamelist.xml", `<gameList><game><path>./other.wad</path><name>Other game</name></game></gameList>`)
	writeRootFile(t, root, "userdata/roms/prboom/prboom.wad", "firmware data")
	writeRootFile(t, root, "userdata/roms/ports/doomengines/iwads/FREEDOOM1.WAD", "PortMaster data")
	detected := testPlatform()
	detected.Dependencies = append(detected.Dependencies, "retroarch")
	manager := Manager{Root: root, Client: rewriteClient(t, server), DeferGameListRefresh: true}.WithPlatform(detected)
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil || !strings.Contains(err.Error(), "libretro-prboom") {
		t.Fatalf("installed without the required core: %v", err)
	}
	assertMissing(t, root, "userdata/roms/prboom/Freedoom/freedoom1.wad")
	detected.Dependencies = append(detected.Dependencies, "libretro-prboom")
	manager = manager.WithPlatform(detected)
	for _, operation := range []Op{OpInstall, OpRepair} {
		if _, err := manager.Apply(context.Background(), operation, pkg); err != nil {
			t.Fatal(err)
		}
		assertRootFile(t, root, "userdata/roms/prboom/Freedoom/freedoom1.wad", "phase one fixture, never executed")
		assertRootFile(t, root, "userdata/roms/prboom/Freedoom/freedoom2.wad", "phase two fixture, never executed")
		assertRootFile(t, root, "userdata/roms/prboom/Freedoom/COPYING.txt", "license fixture")
		assertContains(t, root, "userdata/roms/prboom/gamelist.xml", "./Freedoom/freedoom1.wad")
		for _, name := range []string{"freedoom1.wad", "freedoom2.wad"} {
			info, err := os.Stat(filepath.Join(root, "userdata/roms/prboom/Freedoom", name))
			if err != nil || info.Mode()&0111 != 0 {
				t.Fatalf("ROM was made executable: %s, %v", name, err)
			}
		}
		if operation == OpRepair {
			assertRootFile(t, root, "userdata/roms/prboom/Freedoom/prboom.cfg", "user settings")
			assertRootFile(t, root, "userdata/roms/prboom/Freedoom/prbmsav0.dsg", "fallback save")
			assertRootFile(t, root, "userdata/saves/prboom/freedoom1/prbmsav0.dsg", "phase one save")
			assertRootFile(t, root, "userdata/saves/prboom/freedoom2/prbmsav0.dsg", "phase two save")
		}
		writeRootFile(t, root, "userdata/roms/prboom/Freedoom/prboom.cfg", "user settings")
		writeRootFile(t, root, "userdata/roms/prboom/Freedoom/prbmsav0.dsg", "fallback save")
		writeRootFile(t, root, "userdata/saves/prboom/freedoom1/prbmsav0.dsg", "phase one save")
		writeRootFile(t, root, "userdata/saves/prboom/freedoom2/prbmsav0.dsg", "phase two save")
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"freedoom1.wad", "freedoom2.wad", "COPYING.txt"} {
		assertMissing(t, root, "userdata/roms/prboom/Freedoom/"+name)
	}
	assertRootFile(t, root, "userdata/roms/prboom/Freedoom/prboom.cfg", "user settings")
	assertRootFile(t, root, "userdata/roms/prboom/Freedoom/prbmsav0.dsg", "fallback save")
	assertRootFile(t, root, "userdata/saves/prboom/freedoom1/prbmsav0.dsg", "phase one save")
	assertRootFile(t, root, "userdata/saves/prboom/freedoom2/prbmsav0.dsg", "phase two save")
	assertRootFile(t, root, "userdata/roms/prboom/prboom.wad", "firmware data")
	assertRootFile(t, root, "userdata/roms/ports/doomengines/iwads/FREEDOOM1.WAD", "PortMaster data")
	assertContains(t, root, "userdata/roms/prboom/gamelist.xml", "./other.wad")
	data, err := os.ReadFile(filepath.Join(root, "userdata/roms/prboom/gamelist.xml"))
	if err != nil || strings.Contains(string(data), "./Freedoom/freedoom1.wad") {
		t.Fatalf("owned game menu entry remained after removal: %s, %v", data, err)
	}
}

func TestPocketCuratorLauncherFindsPrivatePayloadAfterInstallAndRepair(t *testing.T) {
	// Only reproduce the launcher's directory selection, not its downloads,
	// mounts, cleanup or application code.
	// PortMaster's device_info.txt clears SCRIPT_DIR before GAMEDIR is set.
	header := "#!/bin/bash\nSCRIPT_DIR=\"$(dirname \"$0\")\"\ndirectory=\"$1\"\nunset SCRIPT_DIR\n"
	before := "GAMEDIR=\"/$directory/ports/pocketcurator\""
	after := "GAMEDIR=\"$(dirname \"$0\")/pocketcurator\"  "
	footer := "\ntest -f \"$GAMEDIR/main.py\" || exit 1\nprintf '%s' \"$GAMEDIR\"\n"
	asset := zipBytes(t, map[string]string{
		"Pocket Curator.sh":           header + before + footer,
		"pocketcurator/main.py":       "payload marker, never executed",
		"pocketcurator/settings.json": "defaults",
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg, err := manifest.Load("../../catalogue/packages/io.github.tomtombombadil.pocketcurator.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	for i := range pkg.Install.BinaryPatches {
		pkg.Install.BinaryPatches[i].Offset = int64(len(header))
		digest := sha256.Sum256([]byte(header + after + footer))
		pkg.Install.BinaryPatches[i].SHA256 = hex.EncodeToString(digest[:])
	}
	for _, operation := range []Op{OpInstall, OpRepair} {
		t.Run(string(operation), func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root with spaces")
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			detected := testPlatform()
			detected.Dependencies = append(detected.Dependencies, "portmaster")
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(detected)
			if operation == OpRepair {
				legacy := pkg
				install := *pkg.Install
				install.BinaryPatches = append([]manifest.BinaryPatch(nil), pkg.Install.BinaryPatches...)
				previous := "GAMEDIR=\"$SCRIPT_DIR/pocketcurator\"      "
				digest := sha256.Sum256([]byte(header + previous + footer))
				install.BinaryPatches[0].AfterHex = hex.EncodeToString([]byte(previous))
				install.BinaryPatches[0].SHA256 = hex.EncodeToString(digest[:])
				legacy.Install = &install
				if _, err := manager.Apply(context.Background(), OpInstall, legacy); err != nil {
					t.Fatal(err)
				}
				writeRootFile(t, root, "userdata/roms/ports/PocketCurator/pocketcurator/settings.json", "my settings")
			}
			if _, err := manager.Apply(context.Background(), operation, pkg); err != nil {
				t.Fatal(err)
			}
			launcher := filepath.Join(root, "userdata/roms/ports/PocketCurator/Pocket Curator.sh")
			output, err := exec.Command("bash", launcher, strings.TrimPrefix(root, "/")+"/userdata/roms").CombinedOutput()
			want := filepath.Join(root, "userdata/roms/ports/PocketCurator/pocketcurator")
			if err != nil || string(output) != want {
				t.Fatalf("launcher did not find its installed payload: got %q, want %q, err %v", output, want, err)
			}
			if operation == OpRepair {
				assertRootFile(t, root, "userdata/roms/ports/PocketCurator/pocketcurator/settings.json", "my settings")
			}
		})
	}
}

func TestUpstreamManagedInstallRepairAndGuardedRemoval(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "upstream launcher", "settings.json": "defaults"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Review.Status = "experimental"
	pkg.Install.UpstreamManaged = true
	pkg.Install.Warning = "App controls updates; close it before Store repair."
	pkg.Install.Destination = "/userdata/system/demo"
	pkg.Install.Preserve = []string{"settings.json"}
	pkg.Install.AllowedWritePaths = []string{"/userdata/system/demo", "/userdata/roms/tools/demo.sh", "/userdata/roms/tools/gamelist.xml"}
	pkg.Install.Menu = &manifest.Menu{Gamelist: "/userdata/roms/tools/gamelist.xml", Path: "./demo.sh", Name: "Demo"}
	pkg.Install.MenuCommand = []string{"/userdata/system/demo/launch.sh", "menu", "a'b; $(exit 9)"}
	pkg.Install.UninstallChecks = []manifest.UninstallCheck{{Path: "/userdata/system/scripts", Contains: "demo/launch.sh", Message: "Remove the Demo hook first; keep data."}}
	writeRootFile(t, root, "userdata/roms/tools/demo.sh", "original menu launcher")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	// Intercept exec so the real generated script exposes its arguments without
	// launching package code. Shell metacharacters must remain literal data.
	output, err := exec.Command("bash", "-c", `exec() { printf '%s\n' "$@"; }; . "$1"`, "test", filepath.Join(root, "userdata/roms/tools/demo.sh")).CombinedOutput()
	if err != nil || string(output) != "/userdata/system/demo/launch.sh\nmenu\na'b; $(exit 9)\n" {
		t.Fatalf("menu launcher changed command arguments: %q, %v", output, err)
	}
	status, err := manager.Status(pkg.ID)
	if err != nil || !status.Healthy {
		t.Fatalf("generated launcher must be a healthy managed file: %#v, %v", status, err)
	}
	writeRootFile(t, root, "userdata/system/demo/settings.json", "my settings")
	writeRootFile(t, root, "userdata/system/demo/launch.sh", "upstream-updated launcher")
	writeRootFile(t, root, "userdata/system/demo/session.db", "session history")
	status, err = manager.Status(pkg.ID)
	if err != nil || status.Healthy || len(status.Issues) != 1 || !strings.Contains(status.Issues[0].Check, "upstream-managed") {
		t.Fatalf("upstream change was not disclosed: %#v, %v", status, err)
	}
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/system/demo/launch.sh", "upstream launcher")
	assertRootFile(t, root, "userdata/system/demo/settings.json", "my settings")
	for _, test := range []struct{ name, data string }{
		{"hook", "#!/bin/sh\nexec /userdata/system/DEMO/launch.sh\n"},
		{"oversized hook", strings.Repeat("#", (1<<20)+1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeRootFile(t, root, "userdata/system/scripts/game.sh", test.data)
			if _, err := manager.Uninstall(context.Background(), pkg.ID); err == nil {
				t.Fatal("unsafe hook allowed removal")
			}
			assertRootFile(t, root, "userdata/system/demo/launch.sh", "upstream launcher")
			assertRootFile(t, root, "userdata/system/scripts/game.sh", test.data)
			assertContains(t, root, "userdata/roms/tools/gamelist.xml", "./demo.sh")
		})
	}
	if err := os.Remove(filepath.Join(root, "userdata/system/scripts/game.sh")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "userdata/system/scripts/link.sh")); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err == nil {
		t.Fatal("symlink hook allowed removal")
	}
	if err := os.Remove(filepath.Join(root, "userdata/system/scripts/link.sh")); err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/system/scripts/other.sh", "unrelated hook")
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo.sh", "original menu launcher")
	assertRootFile(t, root, "userdata/system/demo/settings.json", "my settings")
	assertRootFile(t, root, "userdata/system/demo/session.db", "session history")
	assertRootFile(t, root, "userdata/system/scripts/other.sh", "unrelated hook")
	assertMissing(t, root, "userdata/system/demo/launch.sh")
}

func TestKnulliWebUILifecyclePreservesConfigAndRequiresServiceCleanup(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.kubrick89.knulli-webui.json")
	if err != nil {
		t.Fatal(err)
	}
	asset := zipBytes(t, map[string]string{
		"services/knulli_webui": "reviewed service",
		"config.example.json":   "defaults",
		"knulli_webui/webui.py": "reviewed source",
	})
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	pkg.Install.BinaryPatches = nil // Synthetic inventory, not the publisher's service bytes.
	server := serveAsset(t, asset)
	defer server.Close()
	root := t.TempDir()
	info := testPlatform()
	info.Dependencies = append(info.Dependencies, "python3")
	manager := Manager{Root: root, Client: rewriteClient(t, server), DeferGameListRefresh: true}.WithPlatform(info)
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	const app = "userdata/system/knulli-webui/"
	assertRootFile(t, root, app+"knulli_webui/config.json", "defaults")
	assertMissing(t, root, "userdata/system/services/knulli_webui")
	assertContains(t, root, "userdata/roms/tools/Knulli WebUI.sh", "start")
	writeRootFile(t, root, app+"knulli_webui/config.json", "private credentials")
	writeRootFile(t, root, app+"knulli_webui/webui.py", "damaged")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, app+"knulli_webui/webui.py", "reviewed source")
	assertRootFile(t, root, app+"knulli_webui/config.json", "private credentials")
	for _, active := range []struct{ path, body string }{
		{app + "knulli_webui/service.pid", "1234"},
		{"userdata/system/services/knulli_webui", "legacy service"},
		{"userdata/system/custom.sh", "/userdata/system/knulli-webui/services/knulli_webui start"},
	} {
		writeRootFile(t, root, active.path, active.body)
		if _, err := manager.Uninstall(context.Background(), pkg.ID); err == nil {
			t.Fatalf("removal accepted uncleared service state: %s", active.path)
		}
		assertRootFile(t, root, app+"services/knulli_webui", "reviewed service")
		assertRootFile(t, root, app+"knulli_webui/config.json", "private credentials")
		if err := os.Remove(filepath.Join(root, active.path)); err != nil {
			t.Fatal(err)
		}
	}
	writeRootFile(t, root, "userdata/saves/example.srm", "saved game")
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, app+"knulli_webui/config.json", "private credentials")
	assertRootFile(t, root, "userdata/saves/example.srm", "saved game")
	assertMissing(t, root, app+"services/knulli_webui")
	assertMissing(t, root, "userdata/roms/tools/Knulli WebUI.sh")
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil {
		t.Fatal("reinstall ignored retained external configuration")
	}
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, app+"knulli_webui/config.json", "private credentials")
}

func TestRAOfflineProxyRemovalRequiresRestoredRetroArchCustomConfig(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.misantronic.raofflineproxy.json")
	if err != nil {
		t.Fatal(err)
	}
	asset := zipBytes(t, map[string]string{
		"scripts/launcher-raofflineproxy":           "reviewed launcher",
		"scripts/launcher-raofflineproxy-uninstall": "never executed",
	})
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	pkg.Install.StripComponents = 0
	server := serveAsset(t, asset)
	defer server.Close()
	root := t.TempDir()
	info := testPlatform()
	info.Dependencies = append(info.Dependencies, "python3.12", "pygame")
	manager := Manager{Root: root, Client: rewriteClient(t, server), DeferGameListRefresh: true}.WithPlatform(info)
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	const config = "userdata/system/.config/retroarch/retroarchcustom.cfg"
	const redirected = "cheevos_custom_host = \"http://127.0.0.1:8080\"\n"
	writeRootFile(t, root, config, redirected)
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err == nil {
		t.Fatal("removal accepted an emulator still pointing to the proxy")
	}
	assertRootFile(t, root, config, redirected)
	assertRootFile(t, root, "userdata/system/raofflineproxy/bin/raofflineproxy", "reviewed launcher")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "./RAOfflineProxy.sh")
	if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("blocked removal changed installed health: %#v, %v", status, err)
	}
	const restored = "cheevos_custom_host = \"\"\n"
	writeRootFile(t, root, config, restored)
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, config, restored)
	assertMissing(t, root, "userdata/system/raofflineproxy/bin/raofflineproxy")
	assertMissing(t, root, "userdata/roms/tools/RAOfflineProxy.sh")
}

func TestHandheldCoreLifecycleLeavesFirmwareAndSavesUntouched(t *testing.T) {
	pkg, err := manifest.Load("../../catalogue/packages/io.github.squirbie.handheld-link-cores.json")
	if err != nil {
		t.Fatal(err)
	}
	asset := zipBytes(t, map[string]string{
		"gba-mgba-dual/mgba_dual_libretro.so":   "library data, not a process launcher",
		"gba-mgba-dual/mgba_dual_libretro.info": "core information",
	})
	pkg.Release = testPackage(pkg.Release.URL, asset, pkg.Version).Release
	server := serveAsset(t, asset)
	defer server.Close()
	root := t.TempDir()
	info := testPlatform()
	info.Dependencies = append(info.Dependencies, "libm", "retroarch")
	manager := Manager{Root: root, Client: rewriteClient(t, server), DeferGameListRefresh: true}.WithPlatform(info)
	untouched := map[string]string{
		"usr/lib/libretro/mgba_libretro.so": "stock core",
		"userdata/system/knulli.conf":       "existing game settings",
		"userdata/roms/tools/gamelist.xml":  "<gameList/>",
		"userdata/saves/gba/game.srm":       "original save",
	}
	for path, value := range untouched {
		writeRootFile(t, root, path, value)
	}
	const destination = "userdata/system/handheld-link-cores/mgba-dual/"
	for _, op := range []Op{OpInstall, OpUpdate, OpRepair} {
		if op == OpUpdate {
			pkg.Version += "-fixture-update"
			writeRootFile(t, root, destination+"saves/private.srm", "private save")
		}
		if op == OpRepair {
			writeRootFile(t, root, destination+"mgba_dual_libretro.so", "damaged")
		}
		if _, err := manager.Apply(context.Background(), op, pkg); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		assertRootFile(t, root, destination+"mgba_dual_libretro.so", "library data, not a process launcher")
		if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy || status.Version != pkg.Version {
			t.Fatalf("%s health: %#v, %v", op, status, err)
		}
		for path, value := range untouched {
			assertRootFile(t, root, path, value)
		}
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, root, destination+"mgba_dual_libretro.so")
	assertRootFile(t, root, destination+"saves/private.srm", "private save")
	for path, value := range untouched {
		assertRootFile(t, root, path, value)
	}
	assertMissing(t, root, "usr/lib/libretro/mgba_dual_libretro.so")
	assertMissing(t, root, "userdata/system/scripts")
}

func TestUninstallPresenceCheckLeavesPackageIntactUntilCleanup(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "launcher"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Install.UninstallChecks = []manifest.UninstallCheck{{Path: "/userdata/system/demo.pid", Message: "Stop Demo first."}}
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/system/demo.pid", "123")
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err == nil || !strings.Contains(err.Error(), "Stop Demo first") {
		t.Fatalf("expected cleanup instruction, got %v", err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "launcher")
	if err := os.Remove(filepath.Join(root, "userdata/system/demo.pid")); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, root, "userdata/roms/tools/demo/launch.sh")
}

func TestManageExistingRepairUpdateAndUninstallEndToEnd(t *testing.T) {
	root := t.TempDir()
	diagnosticLog, err := diagnostics.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original launcher")
	writeRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user configuration")
	gamelist, err := os.ReadFile("testdata/gamelist.xml")
	if err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", string(gamelist))

	v1 := zipBytes(t, map[string]string{
		"launch.sh":    "version one",
		"config.ini":   "default configuration",
		"obsolete.txt": "remove on update",
	})
	v2 := zipBytes(t, map[string]string{
		"launch.sh":  "version two",
		"config.ini": "new default configuration",
		"added.txt":  "new file",
	})
	assets := map[string][]byte{"/example/demo/releases/download/v1/demo.zip": v1, "/example/demo/releases/download/v2/demo.zip": v2}
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, found := assets[request.URL.Path]
		if !found {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
		writer.Write(data)
	}))
	defer server.Close()

	manager := Manager{Root: root, Client: rewriteClient(t, server), Diagnostics: diagnosticLog}.WithPlatform(testPlatform())
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", v1, "1.0.0")
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err != nil {
		t.Fatal(err)
	}
	status, err := manager.Status(pkg.ID)
	if err != nil || !status.Installed || status.Healthy {
		t.Fatalf("changed external files should need repair after management: %#v, %v", status, err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original launcher")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "version one")
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user configuration")
	assertRootFile(t, root, "userdata/roms/tools/demo/obsolete.txt", "remove on update")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<image>./images/existing.png</image>")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<path>./demo/launch.sh</path>")

	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "damaged")
	status, err = manager.Status(pkg.ID)
	if err != nil || status.Healthy {
		t.Fatalf("damaged file was not detected: %#v, %v", status, err)
	}
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "version one")

	updated := testPackage("https://github.com/example/demo/releases/download/v2/demo.zip", v2, "2.0.0")
	if _, err := manager.Apply(context.Background(), OpUpdate, updated); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "version two")
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user configuration")
	assertRootFile(t, root, "userdata/roms/tools/demo/added.txt", "new file")
	assertMissing(t, root, "userdata/roms/tools/demo/obsolete.txt")

	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original launcher")
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user configuration")
	assertMissing(t, root, "userdata/roms/tools/demo/added.txt")
	assertMissing(t, root, "userdata/system/knulli-app-store/installed/org.example.demo.json")
	assertNotContains(t, root, "userdata/roms/tools/gamelist.xml", "./demo/launch.sh")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<name>Existing Tool</name>")
	logData, err := os.ReadFile(filepath.Join(root, "userdata/system/logs/knulli-app-store.log"))
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"event=operation_start", "event=compatibility_allowed", "event=download_start", "event=download_verified", "event=extraction_complete", "event=transaction_begin", "event=backup_complete", "event=operation_complete"} {
		if !strings.Contains(string(logData), event) {
			t.Fatalf("operation log lacks %s: %s", event, logData)
		}
	}
}

func TestFailedGamelistUpdateRollsBackFiles(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original")
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList><broken></gameList>")
	asset := zipBytes(t, map[string]string{"launch.sh": "replacement"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Install.Menu.Path = "./demo-menu.sh"
	pkg.Install.MenuCommand = []string{"/userdata/roms/tools/demo/launch.sh", "menu"}
	pkg.Install.AllowedWritePaths = append(pkg.Install.AllowedWritePaths, "/userdata/roms/tools/demo-menu.sh")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err == nil || !strings.Contains(err.Error(), "parse gamelist") {
		t.Fatalf("expected gamelist failure, got %v", err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original")
	assertMissing(t, root, "userdata/roms/tools/demo-menu.sh")
	assertMissing(t, root, "userdata/system/knulli-app-store/installed/org.example.demo.json")
	assertMissing(t, root, strings.TrimPrefix(originalPath(pkg.ID, "/userdata/roms/tools/demo/launch.sh"), "/"))
}

func TestUninstallRemovesOwnedMenuEntryAndRefreshesGameList(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "managed"})
	assetServer := serveAsset(t, asset)
	defer assetServer.Close()
	refreshCalls := 0
	refreshServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		refreshCalls++
		if request.Method != http.MethodGet || request.URL.Path != "/reloadgames" {
			t.Fatalf("unexpected refresh request: %s %s", request.Method, request.URL.Path)
		}
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer refreshServer.Close()
	var outcomes []OperationOutcome
	manager := Manager{
		Root: root, Client: rewriteClient(t, assetServer),
		RefreshClient: refreshServer.Client(), RefreshURL: refreshServer.URL + "/reloadgames",
	}.WithPlatform(testPlatform())
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	outcome, err := manager.Apply(context.Background(), OpInstall, pkg)
	if err != nil {
		t.Fatal(err)
	}
	outcomes = append(outcomes, outcome)
	outcome, err = manager.Uninstall(context.Background(), pkg.ID)
	if err != nil {
		t.Fatal(err)
	}
	outcomes = append(outcomes, outcome)
	if refreshCalls != 2 || len(outcomes) != 2 || !outcomes[0].GameListRefreshAccepted || !outcomes[1].GameListRefreshAccepted {
		t.Fatalf("game-list refresh outcomes are wrong: calls=%d outcomes=%#v", refreshCalls, outcomes)
	}
	assertNotContains(t, root, "userdata/roms/tools/gamelist.xml", "./demo/launch.sh")
}

func TestSharedPreExistingMenuEntryIsNotOwnedOrRemoved(t *testing.T) {
	root := t.TempDir()
	const existingMenu = `<gameList><game><path>./demo/launch.sh</path><name>Manual Demo</name><custom>keep</custom></game></gameList>`
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", existingMenu)
	asset := zipBytes(t, map[string]string{"launch.sh": "managed"})
	server := serveAsset(t, asset)
	defer server.Close()
	var outcomes []OperationOutcome
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Install.Menu.Image = "./demo/cover.png"
	outcome, err := manager.Apply(context.Background(), OpInstall, pkg)
	if err != nil {
		t.Fatal(err)
	}
	outcomes = append(outcomes, outcome)
	baseGuard, err := safefs.NewGuard(root, []string{managerPath})
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadState(baseGuard, pkg.ID)
	if err != nil || state.MenuOwned {
		t.Fatalf("manual menu entry became manager-owned: %#v, %v", state, err)
	}
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<desc>Fixture utility.</desc>")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<image>./demo/cover.png</image>")
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", existingMenu)
	if repaired, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil || !repaired.GameListChanged {
		t.Fatalf("repair of missing metadata = %#v, %v", repaired, err)
	}
	state, err = loadState(baseGuard, pkg.ID)
	if err != nil || state.MenuOwned {
		t.Fatalf("repair claimed the shared entry: %#v, %v", state, err)
	}
	if repaired, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil || repaired.GameListChanged {
		t.Fatalf("repeated metadata repair = %#v, %v", repaired, err)
	}
	outcome, err = manager.Uninstall(context.Background(), pkg.ID)
	if err != nil {
		t.Fatal(err)
	}
	outcomes = append(outcomes, outcome)
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<name>Manual Demo</name>")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<custom>keep</custom>")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<image>./demo/cover.png</image>")
	if len(outcomes) != 2 || !outcomes[0].GameListChanged || outcomes[1].GameListChanged {
		t.Fatalf("metadata fill must refresh, but uninstall must preserve the shared entry: %#v", outcomes)
	}
}

func TestUninstallGamelistFailureRollsBackManagedFilesAndState(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "managed"})
	server := serveAsset(t, asset)
	defer server.Close()
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList><broken></gameList>")
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err == nil || !strings.Contains(err.Error(), "parse gamelist") {
		t.Fatalf("expected uninstall gamelist failure, got %v", err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "managed")
	if status, err := manager.Status(pkg.ID); err != nil || !status.Installed {
		t.Fatalf("uninstall rollback lost state: %#v, %v", status, err)
	}
}

func TestRefreshFailureRequiresRestartWithoutFailingOperation(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "managed"})
	assetServer := serveAsset(t, asset)
	defer assetServer.Close()
	refreshServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unavailable", http.StatusServiceUnavailable)
	}))
	defer refreshServer.Close()
	manager := Manager{
		Root: root, Client: rewriteClient(t, assetServer),
		RefreshClient: refreshServer.Client(), RefreshURL: refreshServer.URL,
	}.WithPlatform(testPlatform())
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	outcome, err := manager.Apply(context.Background(), OpInstall, pkg)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.GameListChanged || !outcome.RestartRequired || outcome.GameListRefreshAccepted {
		t.Fatalf("failed refresh did not require restart: %#v", outcome)
	}
	if status, err := manager.Status(pkg.ID); err != nil || !status.Installed {
		t.Fatalf("refresh failure rolled back committed install: %#v, %v", status, err)
	}
}

func TestChecksumFailureWritesNoPackageFiles(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "replacement"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Release.SHA256 = strings.Repeat("0", 64)
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
		t.Fatalf("expected checksum failure, got %v", err)
	}
	assertMissing(t, root, "userdata/roms/tools/demo/launch.sh")
}

// An operation cancelled while a release is extracting has to stop there rather
// than at the end of the archive: the user asked to interrupt a large install,
// so the staging work is discarded and the destination is left exactly as it
// was found. The staging directory is the trigger, which is what proves the
// cancellation landed inside extraction — a cancellation that fired during the
// download or the free-space check would make this test pass without
// exercising the behaviour it is named for.
func TestCancelledExtractionLeavesNoPartialInstall(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "managed", "tool": "binary"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())

	cancelled := &stagingContext{
		Context: context.Background(),
		pattern: filepath.Join(root, filepath.FromSlash(managerPath), "work-*", "staging", "*"),
	}
	if _, err := manager.Apply(cancelled, OpInstall, pkg); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected the cancelled extraction to be reported, got %v", err)
	}
	if !cancelled.reachedExtraction {
		t.Fatal("the context was cancelled before extraction began, so no interrupted extraction was exercised")
	}
	assertMissing(t, root, "userdata/roms/tools/demo/launch.sh")
	assertMissing(t, root, "userdata/roms/tools/demo/tool")
	assertMissing(t, root, "userdata/system/knulli-app-store/installed/org.example.demo.json")
	staging, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(managerPath), "work-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(staging) != 0 {
		t.Fatalf("a cancelled extraction left %d staging directories behind: %v", len(staging), staging)
	}
}

// stagingContext reports cancellation once extraction has written into the
// staging tree, and records that it did so. A cancellation that fired earlier
// cannot make the test above pass for the wrong reason.
type stagingContext struct {
	context.Context
	pattern           string
	reachedExtraction bool
}

func (c *stagingContext) Err() error {
	matches, err := filepath.Glob(c.pattern)
	if err == nil && len(matches) > 0 {
		c.reachedExtraction = true
		return context.Canceled
	}
	return nil
}

func TestDeclarativeExecutablesAreRestoredAndRepaired(t *testing.T) {
	root := t.TempDir()
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"launch.sh": {body: "launcher", mode: 0644},
		"tool":      {body: "binary", mode: 0644},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Install.Executables = []string{"launch.sh", "tool"}
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"launch.sh", "tool"} {
		path := filepath.Join(root, "userdata/roms/tools/demo", name)
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("%s mode was not restored: %v, %v", name, info, err)
		}
	}
	tool := filepath.Join(root, "userdata/roms/tools/demo/tool")
	if err := os.Chmod(tool, 0644); err != nil {
		t.Fatal(err)
	}
	if status, err := manager.Status(pkg.ID); err != nil || status.Healthy {
		t.Fatalf("changed executable mode was not detected: %#v, %v", status, err)
	}
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(tool); err != nil || info.Mode().Perm() != 0755 {
		t.Fatalf("repair did not restore executable mode: %v, %v", info, err)
	}
}

func TestPlayTimeFirstLaunchHealthRepairAndUninstallOnExperimentalDevices(t *testing.T) {
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"PlayTime/icons/playtime.png": {body: "icon", mode: 0644},
		"PlayTime/playtime":           {body: "reviewed arm64 binary", mode: 0644},
		"PlayTime/playtime.sh":        {body: "reviewed launcher", mode: 0644},
	})
	server := serveAsset(t, asset)
	defer server.Close()

	for _, current := range []platform.Info{
		{Firmware: "knulli", Version: "scarab 2026/08/19 16:06", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc", "libresolv", "libpthread"}, Device: "trimui-smart-pro", Resolution: "1280x720"},
		{Firmware: "knulli", Version: "scarab 2026/08/19 16:06", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc", "libresolv", "libpthread"}, Device: "magicx-zero-28", Resolution: "640x480"},
	} {
		t.Run(current.Device, func(t *testing.T) {
			root := t.TempDir()
			logger, err := diagnostics.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			pkg := playTimeTestPackage(t, asset)
			manager := Manager{Root: root, Client: rewriteClient(t, server), Diagnostics: logger}.WithPlatform(current)

			if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
				t.Fatal(err)
			}
			assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<path>./PlayTime/playtime.sh</path>")
			assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<desc>Track game play time and view your play statistics on Knulli.</desc>")
			assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<image>./PlayTime/icons/playtime.png</image>")
			baseGuard, err := safefs.NewGuard(root, []string{managerPath})
			if err != nil {
				t.Fatal(err)
			}
			state, err := loadState(baseGuard, pkg.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, file := range state.Files {
				info, err := os.Stat(filepath.Join(root, strings.TrimPrefix(file.Path, "/")))
				if err != nil || file.Mode != uint32(info.Mode().Perm()) {
					t.Fatalf("state did not record destination mode for %s: state=%04o info=%v err=%v", file.Path, file.Mode, info, err)
				}
			}

			// These files are created or changed by PlayTime at runtime and are not immutable release files.
			writeRootFile(t, root, "userdata/system/configs/playtime/playtime.db", "play statistics")
			writeRootFile(t, root, "userdata/system/scripts/playtime-hook.sh", "runtime hook")
			writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList></gameList>")
			status, err := manager.Status(pkg.ID)
			if err != nil || !status.Healthy || len(status.Issues) != 0 {
				t.Fatalf("normal first-launch files made PlayTime unhealthy: %#v, %v", status, err)
			}

			binary := filepath.Join(root, "userdata/roms/tools/PlayTime/playtime")
			if err := os.WriteFile(binary, []byte("corrupt"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(binary, 0644); err != nil {
				t.Fatal(err)
			}
			status, err = manager.Status(pkg.ID)
			if err != nil || status.Healthy || len(status.Issues) < 2 || status.Issues[0].Check != "content changed" || status.Issues[1].Check != "mode changed" {
				t.Fatalf("immutable corruption lacks useful health reasons: %#v, %v", status, err)
			}
			if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
				t.Fatal(err)
			}
			if status, err = manager.Status(pkg.ID); err != nil || !status.Healthy {
				t.Fatalf("repair did not restore health: %#v, %v", status, err)
			}
			if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
				t.Fatal(err)
			}
			assertRootFile(t, root, "userdata/system/configs/playtime/playtime.db", "play statistics")
			assertRootFile(t, root, "userdata/system/scripts/playtime-hook.sh", "runtime hook")
			logData, err := os.ReadFile(filepath.Join(root, "userdata/system/logs/knulli-app-store.log"))
			if err != nil {
				t.Fatal(err)
			}
			for _, wanted := range []string{"event=package_health_issue", `check="content changed"`, `check="mode changed"`, `path="/userdata/roms/tools/PlayTime/playtime"`} {
				if !strings.Contains(string(logData), wanted) {
					t.Fatalf("health log lacks %q: %s", wanted, logData)
				}
			}
		})
	}
}

func TestPlayTimeMagicXAdoptionAndUninstallPreserveExistingData(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/PlayTime/local-note.txt", "existing note")
	writeRootFile(t, root, "userdata/system/configs/playtime/playtime.db", "existing statistics")
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"PlayTime/icons/playtime.png": {body: "icon", mode: 0644},
		"PlayTime/playtime":           {body: "reviewed arm64 binary", mode: 0644},
		"PlayTime/playtime.sh":        {body: "reviewed launcher", mode: 0644},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := playTimeTestPackage(t, asset)
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(platform.Info{Firmware: "knulli", Version: "scarab", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc"}, Device: "magicx-zero-28", Resolution: "640x480"})
	if existing, err := manager.PreExisting(pkg); err != nil || !existing {
		t.Fatalf("MagicX PlayTime copy was not offered for adoption: existing=%v err=%v", existing, err)
	}
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err != nil {
		t.Fatal(err)
	}
	if status, err := manager.Status(pkg.ID); err != nil || status.Healthy {
		t.Fatalf("incomplete external PlayTime copy did not request repair: %#v, %v", status, err)
	}
	assertMissing(t, root, "userdata/roms/tools/PlayTime/playtime")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("repaired PlayTime was not healthy: %#v, %v", status, err)
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/PlayTime/local-note.txt", "existing note")
	assertRootFile(t, root, "userdata/system/configs/playtime/playtime.db", "existing statistics")
}

func retSendTestPackage(t *testing.T, asset []byte) manifest.Package {
	t.Helper()
	pkg, err := manifest.Load("../../catalogue/packages/io.github.jellydn.retsend.json")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(asset)
	pkg.Release.SHA256 = hex.EncodeToString(digest[:])
	pkg.Release.Size = int64(len(asset))
	reader, err := zip.NewReader(bytes.NewReader(asset), int64(len(asset)))
	if err != nil {
		t.Fatal(err)
	}
	installedSize := int64(0)
	for _, file := range reader.File {
		installedSize += int64(file.UncompressedSize64)
	}
	pkg.Release.InstalledSize = installedSize
	return pkg
}

func TestFileMappingsRejectUnsafeOrAmbiguousInventory(t *testing.T) {
	asset := zipBytes(t, map[string]string{"launch.sh": "launcher", "nested/launch.sh": "nested launcher"})
	server := serveAsset(t, asset)
	defer server.Close()
	for _, mappings := range []map[string]string{
		{"nested/launch.sh": "../escape.sh"},
		{"/nested/launch.sh": "moved.sh"},
		{"launch.sh": "same.sh", "nested/launch.sh": "same.sh"},
		{"nested/launch.sh": "launch.sh"},
		{"absent.sh": "moved.sh"},
	} {
		t.Run(fmt.Sprint(mappings), func(t *testing.T) {
			root := t.TempDir()
			pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
			pkg.Install.FileMappings = mappings
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
			if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil {
				t.Fatal("unsafe or ambiguous mapping accepted")
			}
			assertMissing(t, root, "userdata/roms/tools/demo/launch.sh")
			if status, err := manager.Status(pkg.ID); err != nil || status.Installed {
				t.Fatalf("rejected mapping left installed state: %#v, %v", status, err)
			}
		})
	}
}

func TestRetSendInstallMenuHealthRepairAndUninstallPreserveIdentityAndInbox(t *testing.T) {
	// Exact upstream launcher: mxmgorin/retsend v1.0.0, commit 7968a92.
	launcher, err := os.ReadFile("testdata/retsend-v1.0.0.sh")
	if err != nil {
		t.Fatal(err)
	}
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"tools/Retsend.sh":         {body: string(launcher), mode: 0755},
		"tools/Retsend.sh.keys":    {body: "hotkey mapping", mode: 0644},
		"tools/gamelist.xml":       {body: "upstream package-local menu", mode: 0644},
		"tools/images/retsend.png": {body: "icon", mode: 0644},
		"tools/retsend/retsend":    {body: "reviewed arm64 binary", mode: 0755},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	legacyAsset := zipBytesWithModes(t, map[string]zipFixture{
		"RetSend/LICENSE":    {body: "GPL text", mode: 0644},
		"RetSend/NOTICES":    {body: "third-party notices", mode: 0644},
		"RetSend/README.md":  {body: "readme", mode: 0644},
		"RetSend/RetSend.sh": {body: "reviewed launcher", mode: 0755},
		"RetSend/retsend":    {body: "fork binary", mode: 0755},
	})
	legacyServer := serveAsset(t, legacyAsset)
	defer legacyServer.Close()

	// The launcher's runtime data: configuration, transfer history, TLS identity,
	// the receive inbox, and the SDL preference tree HOME points at inside the
	// package directory. None of these are release inventory.
	runtimeFiles := map[string]string{
		"userdata/system/configs/retsend/config.toml":                 "settings",
		"userdata/system/configs/retsend/history.json":                "transfer history",
		"userdata/system/configs/retsend/identity.key":                "tls private key",
		"userdata/system/configs/retsend/identity.crt":                "tls certificate",
		"userdata/roms/retsend-inbox/handheld-rom.zip":                "received file",
		"userdata/roms/tools/RetSend/.local/share/retsend/prefs.toml": "sdl preference path",
		"userdata/roms/tools/RetSend/retsend-panic.log":               "panic log",
		"userdata/roms/tools/RetSend/tools/retsend/log.txt":           "upstream log",
		"userdata/roms/tools/RetSend/tools/retsend/retsend-panic.log": "upstream panic log",
	}

	for _, current := range []platform.Info{
		{Firmware: "knulli", Version: "scarab 2026/08/19 16:06", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "libc"}, Device: "trimui-smart-pro", Resolution: "1280x720"},
		{Firmware: "knulli", Version: "scarab 2026/08/19 16:06", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "libc"}, Device: "magicx-zero-28", Resolution: "640x480"},
	} {
		for _, previous := range []string{"fresh", "fork", "nested-upstream"} {
			t.Run(current.Device+"/"+previous, func(t *testing.T) {
				root := t.TempDir()
				pkg := retSendTestPackage(t, asset)
				if pkg.Version != "1.0.0" || pkg.Repository != "https://github.com/mxmgorin/retsend" || pkg.Release.URL != "https://github.com/mxmgorin/retsend/releases/download/v1.0.0/retsend-knulli.zip" {
					t.Fatalf("RetSend does not use the upstream Knulli release: %#v", pkg)
				}
				manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(current)
				writeRootFile(t, root, "userdata/roms/tools/Other.sh", "unrelated tool")
				writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList><game><path>./Other.sh</path><name>Other</name></game></gameList>")

				operation := OpInstall
				if previous == "fork" {
					legacy := retSendTestPackage(t, legacyAsset)
					legacy.Version = "0.9.1"
					legacy.Repository = "https://github.com/jellydn/retsend"
					legacy.Release.URL = legacy.Repository + "/releases/download/prerelease/retsend-knulli.zip"
					legacy.Install.StripComponents = 1
					legacy.Install.Launcher = "RetSend.sh"
					legacy.Install.Executables = []string{"RetSend.sh", "retsend"}
					legacy.Install.Menu.Path = "./RetSend/RetSend.sh"
					legacy.Install.Menu.Image = ""
					legacy.Install.FileMappings = nil
					legacy.Install.BinaryPatches = nil
					manager.Client = rewriteClient(t, legacyServer)
					if _, err := manager.Apply(context.Background(), OpInstall, legacy); err != nil {
						t.Fatal(err)
					}
					for relative, body := range runtimeFiles {
						writeRootFile(t, root, relative, body)
					}
					manager.Client = rewriteClient(t, server)
					operation = OpUpdate
				}
				if previous == "nested-upstream" {
					legacy := retSendTestPackage(t, asset)
					legacy.Install.FileMappings = nil
					legacy.Install.Launcher = "tools/Retsend.sh"
					legacy.Install.Executables = []string{"tools/Retsend.sh", "tools/retsend/retsend"}
					legacy.Install.Menu.Path = "./RetSend/tools/Retsend.sh"
					legacy.Install.Menu.Image = ""
					legacy.Install.BinaryPatches = legacy.Install.BinaryPatches[1:]
					legacy.Install.BinaryPatches[0].SHA256 = "85070aacb3c1bc0c9136f8458cce79ccfe34089f471b33f3f480e54f67d50092"
					if _, err := manager.Apply(context.Background(), OpInstall, legacy); err != nil {
						t.Fatal(err)
					}
					operation = OpRepair
				}
				if _, err := manager.Apply(context.Background(), operation, pkg); err != nil {
					t.Fatal(err)
				}
				if previous == "fork" {
					assertMissing(t, root, "userdata/roms/tools/RetSend/retsend")
					for relative, body := range runtimeFiles {
						assertRootFile(t, root, relative, body)
					}
				}
				if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil || !strings.Contains(err.Error(), "already installed") {
					t.Fatalf("repeated install was not rejected: %v", err)
				}
				assertContains(t, root, "userdata/roms/tools/RetSend/RetSend.sh", "RETSEND_DATA_DIR=/userdata/system/configs/retsend RETSEND_SAVE_DIR=/userdata/roms/retsend-inbox")
				assertContains(t, root, "userdata/roms/tools/RetSend/RetSend.sh", `&& pwd)/tools/retsend`)
				assertRootFile(t, root, "userdata/roms/tools/RetSend/RetSend.sh.keys", "hotkey mapping")
				assertMissing(t, root, "userdata/roms/tools/RetSend/tools/Retsend.sh")
				assertMissing(t, root, "userdata/roms/tools/RetSend/tools/Retsend.sh.keys")
				assertRootFile(t, root, "userdata/roms/tools/RetSend/tools/retsend/retsend", "reviewed arm64 binary")
				for _, name := range []string{"RetSend.sh", "tools/retsend/retsend"} {
					info, err := os.Stat(filepath.Join(root, "userdata/roms/tools/RetSend", name))
					if err != nil || info.Mode().Perm() != 0755 {
						t.Fatalf("%s mode was not restored: %v, %v", name, info, err)
					}
				}
				assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<path>./RetSend/RetSend.sh</path>")
				assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<name>RetSend</name>")
				assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<image>./RetSend/tools/images/retsend.png</image>")
				assertNotContains(t, root, "userdata/roms/tools/gamelist.xml", "./RetSend/tools/Retsend.sh")
				assertRootFile(t, root, "userdata/roms/tools/RetSend/tools/gamelist.xml", "upstream package-local menu")

				for relative, body := range runtimeFiles {
					writeRootFile(t, root, relative, body)
				}
				status, err := manager.Status(pkg.ID)
				if err != nil || !status.Healthy || len(status.Issues) != 0 {
					t.Fatalf("normal first-launch files made RetSend unhealthy: %#v, %v", status, err)
				}

				binary := filepath.Join(root, "userdata/roms/tools/RetSend/tools/retsend/retsend")
				if err := os.WriteFile(binary, []byte("corrupt"), 0755); err != nil {
					t.Fatal(err)
				}
				status, err = manager.Status(pkg.ID)
				if err != nil || status.Healthy || len(status.Issues) == 0 || status.Issues[0].Check != "content changed" {
					t.Fatalf("changed reviewed binary was not reported: %#v, %v", status, err)
				}
				if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
					t.Fatal(err)
				}
				assertRootFile(t, root, "userdata/roms/tools/RetSend/tools/retsend/retsend", "reviewed arm64 binary")
				if status, err = manager.Status(pkg.ID); err != nil || !status.Healthy {
					t.Fatalf("repair did not restore health: %#v, %v", status, err)
				}

				if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
					t.Fatal(err)
				}
				assertMissing(t, root, "userdata/roms/tools/RetSend/tools/retsend/retsend")
				assertMissing(t, root, "userdata/roms/tools/RetSend/RetSend.sh")
				assertMissing(t, root, "userdata/roms/tools/RetSend/RetSend.sh.keys")
				assertMissing(t, root, "userdata/system/knulli-app-store/installed/io.github.jellydn.retsend.json")
				assertNotContains(t, root, "userdata/roms/tools/gamelist.xml", "./RetSend/RetSend.sh")
				assertRootFile(t, root, "userdata/roms/tools/Other.sh", "unrelated tool")
				assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<path>./Other.sh</path>")
				for relative, body := range runtimeFiles {
					assertRootFile(t, root, relative, body)
				}
			})
		}
	}
}

func TestRandomPickerLifecyclePreservesStateAndOtherPorts(t *testing.T) {
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"RandomGamePicker.sh": {body: "reviewed launcher", mode: 0755},
		"random-game-picker":  {body: "reviewed aarch64 binary", mode: 0755},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	goAsset := zipBytesWithModes(t, map[string]zipFixture{
		"RandomGamePicker.sh":   {body: "Go launcher", mode: 0755},
		"Play Random Game.sh":   {body: "direct launcher", mode: 0755},
		"random-game-picker":    {body: "Go binary", mode: 0755},
		"assets/DejaVuSans.ttf": {body: "font", mode: 0644},
		"licenses/font.txt":     {body: "font notice", mode: 0644},
		"LICENSE":               {body: "license", mode: 0644},
		"README.md":             {body: "readme", mode: 0644},
		"THIRD_PARTY.md":        {body: "notices", mode: 0644},
	})
	goServer := serveAsset(t, goAsset)
	defer goServer.Close()
	pkg, err := manifest.Load("../../catalogue/packages/io.github.jellydn.random-game-picker.json")
	if err != nil {
		t.Fatal(err)
	}
	stable := pkg
	// Keep the legacy contract independent of the live catalogue version.
	legacyCompatibility := *pkg.Compatibility
	legacyCompatibility.MinimumGLIBC = "2.36"
	legacyCompatibility.Dependencies = []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc"}
	pkg.Compatibility = &legacyCompatibility
	pkg.Version = "0.1.1"
	legacyInstall := *pkg.Install
	pkg.Install = &legacyInstall
	pkg.Install.Executables = []string{"RandomGamePicker.sh", "random-game-picker"}
	pkg.Install.AdditionalMenus = nil
	digest := sha256.Sum256(asset)
	pkg.Release.SHA256 = hex.EncodeToString(digest[:])
	pkg.Release.Size = int64(len(asset))
	pkg.Release.InstalledSize = int64(len("reviewed launcher") + len("reviewed aarch64 binary"))
	for _, device := range []struct{ name, resolution string }{
		{"trimui-smart-pro", "1280x720"}, {"magicx-zero-28", "640x480"},
	} {
		t.Run(device.name, func(t *testing.T) {
			root := t.TempDir()
			current := platform.Info{Firmware: "knulli", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.36", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc"}, Device: device.name, Resolution: device.resolution}
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(current)
			const base = "userdata/roms/ports/RandomGamePicker/"
			const menu = "userdata/roms/ports/gamelist.xml"
			writeRootFile(t, root, "userdata/roms/ports/Other/Other.sh", "other port")
			writeRootFile(t, root, menu, `<gameList><game><path>./Other/Other.sh</path><name>Other</name></game></gameList>`)
			older := current
			older.GLIBCVersion = "2.35"
			if _, err := manager.WithPlatform(older).Apply(context.Background(), OpInstall, pkg); err == nil {
				t.Fatal("older glibc was accepted")
			}
			assertMissing(t, root, base+"random-game-picker")
			if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil {
				t.Fatal("repeated install was accepted")
			}
			writeRootFile(t, root, base+"state/settings.json", `{"favorites":true}`)
			writeRootFile(t, root, base+"state/last-run.log", "one session")
			writeRootFile(t, root, base+"random-game-picker", "damaged")
			if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
				t.Fatal(err)
			}
			assertRootFile(t, root, base+"random-game-picker", "reviewed aarch64 binary")
			assertContains(t, root, menu, "./RandomGamePicker/RandomGamePicker.sh")
			if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
				t.Fatalf("repair health: %#v, %v", status, err)
			}
			updated := stable
			updated.Release = testPackage(pkg.Release.URL, goAsset, updated.Version).Release
			if _, err := manager.Apply(context.Background(), OpUpdate, updated); err == nil {
				t.Fatal("Go update accepted without SDL2_gfx")
			}
			assertRootFile(t, root, base+"random-game-picker", "reviewed aarch64 binary")
			current.Dependencies = append(current.Dependencies, "sdl2-gfx")
			manager = manager.WithPlatform(current)
			manager.Client = rewriteClient(t, goServer)
			if _, err := manager.Apply(context.Background(), OpUpdate, updated); err != nil {
				t.Fatal(err)
			}
			assertRootFile(t, root, base+"random-game-picker", "Go binary")
			assertRootFile(t, root, base+"Play Random Game.sh", "direct launcher")
			assertContains(t, root, menu, "./RandomGamePicker/Play Random Game.sh")
			assertRootFile(t, root, base+"assets/DejaVuSans.ttf", "font")
			writeRootFile(t, root, base+"state/ui.log", "Go UI session")
			if _, err := manager.Apply(context.Background(), OpRepair, updated); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
				t.Fatal(err)
			}
			assertMissing(t, root, base+"random-game-picker")
			assertMissing(t, root, base+"RandomGamePicker.sh")
			assertMissing(t, root, base+"Play Random Game.sh")
			assertNotContains(t, root, menu, "./RandomGamePicker/RandomGamePicker.sh")
			assertNotContains(t, root, menu, "./RandomGamePicker/Play Random Game.sh")
			assertContains(t, root, menu, "./Other/Other.sh")
			assertRootFile(t, root, "userdata/roms/ports/Other/Other.sh", "other port")
			assertRootFile(t, root, base+"state/settings.json", `{"favorites":true}`)
			assertRootFile(t, root, base+"state/last-run.log", "one session")
			assertRootFile(t, root, base+"state/ui.log", "Go UI session")
		})
	}
	t.Run("menu-failure-rolls-back", func(t *testing.T) {
		root := t.TempDir()
		writeRootFile(t, root, "userdata/roms/ports/gamelist.xml", "<gameList><broken></gameList>")
		current := platform.Info{Firmware: "knulli", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.36", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc"}, Device: "trimui-smart-pro", Resolution: "1280x720"}
		manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(current)
		if _, err := manager.Apply(context.Background(), OpInstall, pkg); err == nil || !strings.Contains(err.Error(), "parse gamelist") {
			t.Fatalf("expected menu parsing failure, got %v", err)
		}
		assertMissing(t, root, "userdata/roms/ports/RandomGamePicker/random-game-picker")
		assertMissing(t, root, "userdata/system/knulli-app-store/installed/io.github.jellydn.random-game-picker.json")
		assertRootFile(t, root, "userdata/roms/ports/gamelist.xml", "<gameList><broken></gameList>")
	})
}

func TestGroutPreviousVersionUpdateRepairRollbackAndUninstallPreserveState(t *testing.T) {
	root := t.TempDir()
	v51 := zipBytes(t, map[string]string{"Grout.sh": "launcher 5.1", "grout": "binary 5.1"})
	v52 := zipBytes(t, map[string]string{"Grout.sh": "launcher 5.2", "grout": "binary 5.2"})
	assets := map[string][]byte{"/example/demo/releases/download/v5.1/grout.zip": v51, "/example/demo/releases/download/v5.2/grout.zip": v52}
	server := httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		data, ok := assets[request.URL.Path]
		if !ok {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Length", strconv.Itoa(len(data)))
		writer.Write(data)
	}))
	defer server.Close()
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	old := groutTestPackage(t, v51, "https://github.com/example/demo/releases/download/v5.1/grout.zip", "5.1.0.0")
	if _, err := manager.Apply(context.Background(), OpInstall, old); err != nil {
		t.Fatal(err)
	}
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<desc>Browse your RomM library and sync games to your handheld.</desc>")
	assertContains(t, root, "userdata/roms/tools/gamelist.xml", "<image>./Grout/logo.png</image>")
	for name, body := range map[string]string{"config.json": "credentials", "save_slots.json": "slots", ".cache/grout.db": "cache", "logs/grout.log": "log"} {
		writeRootFile(t, root, "userdata/roms/tools/Grout/"+name, body)
	}
	current := groutTestPackage(t, v52, "https://github.com/example/demo/releases/download/v5.2/grout.zip", "5.2.0.0")
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList><broken></gameList>")
	if _, err := manager.Apply(context.Background(), OpUpdate, current); err == nil || !strings.Contains(err.Error(), "parse gamelist") {
		t.Fatalf("expected update rollback trigger, got %v", err)
	}
	assertRootFile(t, root, "userdata/roms/tools/Grout/grout", "binary 5.1")
	for name, body := range map[string]string{"config.json": "credentials", "save_slots.json": "slots", ".cache/grout.db": "cache", "logs/grout.log": "log"} {
		assertRootFile(t, root, "userdata/roms/tools/Grout/"+name, body)
	}
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList></gameList>")
	if _, err := manager.Apply(context.Background(), OpUpdate, current); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/Grout/grout", "binary 5.2")
	writeRootFile(t, root, "userdata/roms/tools/Grout/grout", "damaged")
	if _, err := manager.Apply(context.Background(), OpRepair, current); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/Grout/grout", "binary 5.2")
	if _, err := manager.Uninstall(context.Background(), current.ID); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"config.json": "credentials", "save_slots.json": "slots", ".cache/grout.db": "cache", "logs/grout.log": "log"} {
		assertRootFile(t, root, "userdata/roms/tools/Grout/"+name, body)
	}
}

func groutTestPackage(t *testing.T, asset []byte, url, version string) manifest.Package {
	t.Helper()
	reviewed, err := manifest.Load("../../catalogue/packages/app.romm.grout.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg := testPackage(url, asset, version)
	pkg.ID = "app.romm.grout"
	pkg.Name = "Grout"
	pkg.Install.Destination = "/userdata/roms/tools/Grout"
	pkg.Install.Launcher = "Grout.sh"
	pkg.Install.Executables = []string{"Grout.sh", "grout"}
	pkg.Install.Preserve = []string{"config.json", "save_slots.json", ".cache", "logs"}
	pkg.Install.AllowedWritePaths = []string{"/userdata/roms/tools/Grout", "/userdata/roms/tools/gamelist.xml"}
	pkg.Install.Menu = reviewed.Install.Menu
	return pkg
}

func playTimeTestPackage(t *testing.T, asset []byte) manifest.Package {
	t.Helper()
	pkg, err := manifest.Load("../../catalogue/packages/io.github.unitreign.playtime.json")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(asset)
	pkg.Release.URL = "https://github.com/unitreign/playtime/releases/download/v1.0.0/PlayTime.zip"
	pkg.Release.SHA256 = hex.EncodeToString(digest[:])
	pkg.Release.Size = int64(len(asset))
	pkg.Release.InstalledSize = int64(len("icon") + len("reviewed arm64 binary") + len("reviewed launcher"))
	return pkg
}

func TestAdoptBacksUpExistingFilesAndUninstallRestoresThem(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "old launcher")
	writeRootFile(t, root, "userdata/roms/tools/demo/config.ini", "old credentials")
	writeRootFile(t, root, "userdata/roms/tools/demo/local-config.ini", "local credentials")
	writeRootFile(t, root, "userdata/roms/tools/demo/tool", "reviewed binary")
	writeRootFile(t, root, "userdata/roms/tools/demo/unknown/cache.db", "old cache")
	writeRootFile(t, root, "userdata/roms/tools/demo/logs/session.log", "old log")
	writeRootFile(t, root, "userdata/system/configs/playtime/playtime.db", "statistics")
	asset := zipBytes(t, map[string]string{
		"launch.sh":  "reviewed launcher",
		"config.ini": "default configuration",
		"tool":       "reviewed binary",
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Install.Preserve = append(pkg.Install.Preserve, "local-config.ini", "logs")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	preExisting, err := manager.PreExisting(pkg)
	if err != nil || !preExisting {
		t.Fatalf("existing package was not detected: %v, %v", preExisting, err)
	}
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err == nil || !strings.Contains(err.Error(), "already installed") {
		t.Fatalf("repeated install was not rejected: %v", err)
	}
	baseGuard, err := safefs.NewGuard(root, []string{managerPath})
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadState(baseGuard, pkg.ID)
	if err != nil || len(state.Originals) != 6 {
		t.Fatalf("pre-existing inventory was not saved: %#v, %v", state, err)
	}
	for _, backup := range state.Originals {
		if host, err := baseGuard.Resolve(backup); err != nil {
			t.Fatal(err)
		} else if info, err := os.Stat(host); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("missing adoption backup %s: %v", backup, err)
		}
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "old launcher")
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "reviewed launcher")
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "old credentials")
	writeRootFile(t, root, "userdata/roms/tools/demo/config.ini", "updated credentials")
	writeRootFile(t, root, "userdata/roms/tools/demo/local-config.ini", "updated local credentials")
	writeRootFile(t, root, "userdata/roms/tools/demo/unknown/cache.db", "changed cache")
	writeRootFile(t, root, "userdata/roms/tools/demo/logs/session.log", "new log")
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "old launcher")
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "updated credentials")
	assertRootFile(t, root, "userdata/roms/tools/demo/local-config.ini", "updated local credentials")
	assertRootFile(t, root, "userdata/roms/tools/demo/unknown/cache.db", "changed cache")
	assertRootFile(t, root, "userdata/roms/tools/demo/logs/session.log", "new log")
	assertRootFile(t, root, "userdata/system/configs/playtime/playtime.db", "statistics")
	assertRootFile(t, root, "userdata/roms/tools/demo/tool", "reviewed binary")
}

func TestAdoptionRejectsNonRegularExistingPaths(t *testing.T) {
	root := t.TempDir()
	destination := filepath.Join(root, "userdata/roms/tools/demo")
	if err := os.MkdirAll(destination, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(destination, "unsafe-link")); err != nil {
		t.Fatal(err)
	}
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed"})
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	if _, err := (Manager{Root: root}).WithPlatform(testPlatform()).Apply(context.Background(), OpInstall, pkg); err == nil || !strings.Contains(err.Error(), "non-regular") {
		t.Fatalf("expected unsafe adoption rejection, got %v", err)
	}
}

func TestInstallRejectsAnExternalCopyAndNamesTheOnScreenAction(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "external copy")
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	_, err := (Manager{Root: root}).WithPlatform(testPlatform()).Apply(context.Background(), OpInstall, pkg)
	want := "an external installation exists; use Manage existing"
	if err == nil || err.Error() != want {
		t.Fatalf("external copy error = %v, want %q", err, want)
	}
}

func TestRolledBackDestinationSkeletonIsNotAnExternalInstallation(t *testing.T) {
	root := t.TempDir()
	// A failed write can leave the destination directory tree behind after
	// every file is rolled back. That skeleton is not an external copy.
	if err := os.MkdirAll(filepath.Join(root, "userdata/roms/tools/demo/icons"), 0755); err != nil {
		t.Fatal(err)
	}
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	existing, err := manager.PreExisting(pkg)
	if err != nil || existing {
		t.Fatalf("directory skeleton was treated as an external copy: existing=%v err=%v", existing, err)
	}
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err == nil || err.Error() != "no external installation was found; use Install" {
		t.Fatalf("adoption of a directory skeleton = %v", err)
	}
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "reviewed launcher")
	if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("install over a directory skeleton was not healthy: %#v, %v", status, err)
	}
}

func TestDestinationFileIsReportedInsteadOfFailingTheCatalogue(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/demo", "not a directory")
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root}.WithPlatform(testPlatform())
	// A non-directory destination is still something the user must move aside,
	// and it must not break status for every package in the catalogue.
	existing, err := manager.PreExisting(pkg)
	if err != nil || !existing {
		t.Fatalf("file at the destination was not reported: existing=%v err=%v", existing, err)
	}
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err == nil || !strings.Contains(err.Error(), "destination is not a directory") {
		t.Fatalf("adoption of a file at the destination = %v", err)
	}
}

func TestUnreadableDestinationIsReportedNotFatal(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of mode")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "userdata/roms/tools/demo/cache"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "userdata/roms/tools/demo/cache"), 0000); err != nil {
		t.Fatal(err)
	}
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	// One destination the manager cannot read must still report what it holds
	// rather than failing status for every package in the catalogue.
	existing, err := (Manager{Root: root}).WithPlatform(testPlatform()).PreExisting(pkg)
	if err != nil || !existing {
		t.Fatalf("unreadable destination = existing=%v err=%v", existing, err)
	}
}

func TestFilesystemNormalizedModeIsNotAHealthIssue(t *testing.T) {
	root := t.TempDir()
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"launch.sh": {body: "reviewed launcher", mode: 0644},
		"data.txt":  {body: "data", mode: 0644},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	pkg.Install.Executables = []string{"launch.sh"}
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "userdata/roms/tools/demo/launch.sh")
	data := filepath.Join(root, "userdata/roms/tools/demo/data.txt")
	// Knulli SD-card filesystems own the mode bits and report 0777 for files
	// the installer requested as 0755 or 0644.
	for path, mode := range map[string]os.FileMode{launcher: 0777, data: 0666} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	status, err := manager.Status(pkg.ID)
	if err != nil || !status.Healthy || len(status.Issues) != 0 {
		t.Fatalf("a wider filesystem mode was reported as a change: %#v, %v", status, err)
	}
	if err := os.Chmod(launcher, 0644); err != nil {
		t.Fatal(err)
	}
	status, err = manager.Status(pkg.ID)
	if err != nil || status.Healthy || len(status.Issues) != 1 || status.Issues[0].Check != "mode changed" || status.Issues[0].Path != "/userdata/roms/tools/demo/launch.sh" {
		t.Fatalf("a lost execute capability was not reported: %#v, %v", status, err)
	}
}

func TestModeIssueCoversEveryCapabilityClass(t *testing.T) {
	file := InstalledFile{Path: "/userdata/roms/tools/demo/launch.sh"}
	tests := []struct {
		name     string
		recorded os.FileMode
		actual   os.FileMode
		issue    bool
	}{
		{name: "unchanged", recorded: 0755, actual: 0755},
		{name: "wider mode from a normalizing filesystem", recorded: 0755, actual: 0777},
		{name: "world permissions narrowed", recorded: 0777, actual: 0755},
		{name: "mode without recorded permissions", recorded: 0, actual: 0600},
		{name: "lost execute", recorded: 0755, actual: 0644, issue: true},
		{name: "lost write", recorded: 0644, actual: 0444, issue: true},
		{name: "lost read", recorded: 0644, actual: 0200, issue: true},
		{name: "owner loses read and write while group keeps read", recorded: 0640, actual: 0040, issue: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			file.Mode = uint32(test.recorded)
			issue := modeIssue(file, test.actual)
			if (issue != nil) != test.issue {
				t.Fatalf("modeIssue(%04o, %04o) = %v, want issue %v", test.recorded, test.actual, issue, test.issue)
			}
			if issue == nil {
				return
			}
			if issue.Check != "mode changed" || issue.Expected != fmt.Sprintf("%04o", test.recorded) || issue.Actual != fmt.Sprintf("%04o", test.actual) {
				t.Fatalf("mode issue did not report expected and actual modes: %#v", issue)
			}
		})
	}
}

func TestHealthCheckHashesContentWhenSizeAndTimeMatch(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(root, "userdata/roms/tools/demo/launch.sh")
	info, err := os.Stat(launcher)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte(strings.Repeat("x", len("reviewed launcher"))), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(launcher, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	status, err := manager.Status(pkg.ID)
	if err != nil || status.Healthy || len(status.Issues) != 1 || status.Issues[0].Check != "content changed" {
		t.Fatalf("same-size content change with restored time was not detected: %#v, %v", status, err)
	}
}

func TestForceReinstallBacksUpEverythingPreservesDataAndCanRepeat(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "damaged launcher")
	writeRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user configuration")
	writeRootFile(t, root, "userdata/roms/tools/demo/unknown/cache.db", "unknown data")
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher", "config.ini": "default configuration"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	now := time.Date(2026, 9, 15, 23, 1, 2, 3, time.UTC)
	refreshes := 0
	refreshServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		refreshes++
		writer.WriteHeader(http.StatusNoContent)
	}))
	defer refreshServer.Close()
	manager := Manager{Root: root, Client: rewriteClient(t, server), Now: func() time.Time { return now }, RefreshClient: refreshServer.Client(), RefreshURL: refreshServer.URL}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpForceReinstall, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "reviewed launcher")
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user configuration")
	assertRootFile(t, root, "userdata/roms/tools/demo/unknown/cache.db", "unknown data")
	backupDirectory := filepath.Join(root, "userdata/system/knulli-app-store/recovery-backups/org.example.demo/20260915T230102.000000003Z")
	data, err := os.ReadFile(filepath.Join(backupDirectory, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var backup recoveryBackup
	if err := json.Unmarshal(data, &backup); err != nil {
		t.Fatal(err)
	}
	if backup.PackageID != pkg.ID || len(backup.Files) != 3 {
		t.Fatalf("recovery inventory is incomplete: %#v", backup)
	}
	for _, file := range backup.Files {
		if file.OriginalPath == "" || file.SHA256 == "" || file.BackupPath == "" {
			t.Fatalf("recovery entry lacks path/hash evidence: %#v", file)
		}
		assertRootFile(t, root, strings.TrimPrefix(file.BackupPath, "/"), map[string]string{
			"/userdata/roms/tools/demo/launch.sh":        "damaged launcher",
			"/userdata/roms/tools/demo/config.ini":       "user configuration",
			"/userdata/roms/tools/demo/unknown/cache.db": "unknown data",
		}[file.OriginalPath])
	}
	if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("force reinstall did not create clean state: %#v, %v", status, err)
	}
	now = now.Add(time.Second)
	if _, err := manager.Apply(context.Background(), OpForceReinstall, pkg); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(filepath.Join(root, "userdata/system/knulli-app-store/recovery-backups/org.example.demo/*/manifest.json"))
	if err != nil || len(backups) != 2 {
		t.Fatalf("repeated force reinstall did not retain separate backups: %v, %v", backups, err)
	}
	if refreshes != 2 {
		t.Fatalf("game list refresh count = %d, want 2 for two proven owned-entry writes", refreshes)
	}
}

func TestForceReinstallMandatoryChecksCannotBeBypassed(t *testing.T) {
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	tests := []struct {
		name   string
		change func(*manifest.Package, *Manager, string)
		want   string
	}{
		{name: "checksum", change: func(pkg *manifest.Package, _ *Manager, _ string) { pkg.Release.SHA256 = strings.Repeat("0", 64) }, want: "SHA-256 mismatch"},
		{name: "compatibility", change: func(_ *manifest.Package, manager *Manager, _ string) { manager.platform.Arch = "x86_64" }, want: "field=architecture"},
		{name: "insufficient space", change: func(_ *manifest.Package, manager *Manager, _ string) {
			manager.AvailableBytes = func(string) (uint64, error) { return 1, nil }
		}, want: "not enough free space"},
		{name: "patch source", change: func(pkg *manifest.Package, _ *Manager, _ string) {
			pkg.Install.BinaryPatches = []manifest.BinaryPatch{{Path: "launch.sh", Offset: 0, BeforeHex: "00", AfterHex: "01", SHA256: strings.Repeat("a", 64)}}
		}, want: "binary patch source mismatch"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original")
			server := serveAsset(t, asset)
			defer server.Close()
			pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
			test.change(&pkg, &manager, root)
			_, err := manager.Apply(context.Background(), OpForceReinstall, pkg)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("force reinstall bypassed %s: %v", test.name, err)
			}
			assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original")
			backups, _ := filepath.Glob(filepath.Join(root, "userdata/system/knulli-app-store/recovery-backups/org.example.demo/*"))
			if len(backups) != 0 {
				t.Fatalf("failed pre-write check retained a backup: %v", backups)
			}
		})
	}
}

func TestBinaryPatchAppliesReviewedBytesAndFinalHash(t *testing.T) {
	before := []byte("prefix-https://grout.romm.app/versions.json-suffix")
	afterURL := "https://self-update.disabled.invalid"
	expected := []byte("prefix-" + afterURL + "-suffix")
	digest := sha256.Sum256(expected)
	host := filepath.Join(t.TempDir(), "grout")
	if err := os.WriteFile(host, before, 0755); err != nil {
		t.Fatal(err)
	}
	files := []storearchive.File{{Path: host, Relative: "grout", Mode: 0755}}
	patches := []manifest.BinaryPatch{{
		Path: "grout", Offset: int64(len("prefix-")),
		BeforeHex: hex.EncodeToString([]byte("https://grout.romm.app/versions.json")),
		AfterHex:  hex.EncodeToString([]byte(afterURL)), SHA256: hex.EncodeToString(digest[:]),
	}}
	if err := applyBinaryPatches(files, patches); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(host)
	if err != nil || !bytes.Equal(data, expected) || files[0].SHA256 != patches[0].SHA256 {
		t.Fatalf("verified updater patch result = %q, sha=%s, err=%v", data, files[0].SHA256, err)
	}
}

func TestGroutAdoptionUsesTransformedHashAndEffectiveDestinationMode(t *testing.T) {
	root := t.TempDir()
	before := []byte("prefix-https://grout.romm.app/versions.json-suffix")
	after := []byte("prefix-https://self-update.disabled.invalid-suffix")
	asset := zipBytesWithModes(t, map[string]zipFixture{
		"Grout/grout":    {body: string(before), mode: 0644},
		"Grout/Grout.sh": {body: "launcher", mode: 0644},
	})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := groutTestPackage(t, asset, "https://github.com/example/demo/releases/download/v5.2/grout.zip", "5.2.0.0")
	pkg.Install.StripComponents = 1
	digest := sha256.Sum256(after)
	pkg.Install.BinaryPatches = []manifest.BinaryPatch{{
		Path: "grout", Offset: int64(len("prefix-")),
		BeforeHex: hex.EncodeToString([]byte("https://grout.romm.app/versions.json")),
		AfterHex:  hex.EncodeToString([]byte("https://self-update.disabled.invalid")),
		SHA256:    hex.EncodeToString(digest[:]),
	}}
	writeRootFile(t, root, "userdata/roms/tools/Grout/grout", string(after))
	writeRootFile(t, root, "userdata/roms/tools/Grout/Grout.sh", "launcher")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpAdopt, pkg); err != nil {
		t.Fatal(err)
	}
	status, err := manager.Status(pkg.ID)
	if err != nil || !status.Healthy {
		t.Fatalf("reviewed transformed Grout files were not healthy: %#v, %v", status, err)
	}
	baseGuard, err := safefs.NewGuard(root, []string{managerPath})
	if err != nil {
		t.Fatal(err)
	}
	state, err := loadState(baseGuard, pkg.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range state.Files {
		info, statErr := os.Stat(filepath.Join(root, strings.TrimPrefix(file.Path, "/")))
		if statErr != nil || file.Mode != uint32(info.Mode().Perm()) {
			t.Fatalf("adoption mode was not normalized for %s: state=%04o info=%v err=%v", file.Path, file.Mode, info, statErr)
		}
	}
	binary := filepath.Join(root, "userdata/roms/tools/Grout/grout")
	if err := os.WriteFile(binary, []byte("changed transformed binary"), 0755); err != nil {
		t.Fatal(err)
	}
	changedDigest := sha256.Sum256([]byte("changed transformed binary"))
	status, err = manager.Status(pkg.ID)
	if err != nil || status.Healthy || len(status.Issues) == 0 || status.Issues[0].Expected != pkg.Install.BinaryPatches[0].SHA256 || status.Issues[0].Actual != hex.EncodeToString(changedDigest[:]) {
		t.Fatalf("Grout health did not report full transformed hashes: %#v, %v", status, err)
	}
	if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
		t.Fatal(err)
	}
	if status, err = manager.Status(pkg.ID); err != nil || !status.Healthy {
		t.Fatalf("Grout repair did not restore transformed health: %#v, %v", status, err)
	}
}

func TestLegacyGroutInstalledStateMigratesToCurrentRuntimeMetadata(t *testing.T) {
	root := t.TempDir()
	pkg, err := manifest.Load("../../catalogue/packages/app.romm.grout.json")
	if err != nil {
		t.Fatal(err)
	}
	pkg.Version = "5.1.0.0"
	pkg.Review.Status = "verified"
	pkg.Compatibility.MinimumVersion = "scarab"
	pkg.Compatibility.ABIs = nil
	pkg.Compatibility.Dependencies = nil
	pkg.Compatibility.DeviceScope = ""
	pkg.Compatibility.DisplayBounds = nil
	pkg.Compatibility.Devices = []string{"trimui-smart-pro"}
	pkg.Compatibility.Resolutions = []string{"1280x720"}
	pkg.Install.BinaryPatches = nil
	state := Installed{Schema: "org.knulli.app-store/installed-state/v1", Manifest: pkg, Originals: map[string]string{}}
	data, err := encodeState(state)
	if err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/system/knulli-app-store/installed/app.romm.grout.json", string(data))
	status, err := (Manager{Root: root}).Status(pkg.ID)
	if err != nil || !status.Installed || status.Version != "5.1.0.0" {
		t.Fatalf("legacy Grout state did not remain updateable: %#v, %v", status, err)
	}
}

func TestLifecycleStatePersistsOperationContextAcrossRestart(t *testing.T) {
	root := t.TempDir()
	first := Manager{Root: root}
	want := LifecycleState{PackageID: "org.example.demo", RequestedOperation: "install", DetectedInstallType: "absent", RetryTarget: "install", Failure: "download release: SHA-256 mismatch"}
	if err := first.RecordLifecycle(want); err != nil {
		t.Fatal(err)
	}
	got, err := (Manager{Root: root}).LifecycleState(want.PackageID)
	if err != nil || got == nil || got.RequestedOperation != want.RequestedOperation || got.DetectedInstallType != want.DetectedInstallType || got.RetryTarget != want.RetryTarget || got.Failure != want.Failure {
		t.Fatalf("lifecycle context did not survive restart: %#v, %v", got, err)
	}
	if err := first.ClearLifecycle(want.PackageID); err != nil {
		t.Fatal(err)
	}
	if got, err := first.LifecycleState(want.PackageID); err != nil || got != nil {
		t.Fatalf("completed lifecycle state was not cleared: %#v, %v", got, err)
	}
}

func TestForceReinstallRejectsArchiveTraversalAndLinks(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"../outside": 0644, "unsafe-link": os.ModeSymlink | 0777} {
		t.Run(strings.ReplaceAll(name, "/", "_"), func(t *testing.T) {
			root := t.TempDir()
			writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original")
			asset := zipBytesWithModes(t, map[string]zipFixture{name: {body: "unsafe", mode: mode}})
			server := serveAsset(t, asset)
			defer server.Close()
			pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
			if _, err := manager.Apply(context.Background(), OpForceReinstall, pkg); err == nil {
				t.Fatal("unsafe archive passed force-reinstall validation")
			}
			assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "original")
		})
	}
}

func TestForceReinstallRollbackAndPowerLossRecoveryRestoreExactState(t *testing.T) {
	root := t.TempDir()
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "before crash")
	writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList><broken></gameList>")
	guard, err := safefs.NewGuard(root, []string{managerPath, "/userdata/roms/tools/demo"})
	if err != nil {
		t.Fatal(err)
	}
	managerHost, err := guard.Resolve(managerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(managerHost, 0700); err != nil {
		t.Fatal(err)
	}
	crashed, err := safefs.Begin(guard, managerHost)
	if err != nil {
		t.Fatal(err)
	}
	if err := crashed.Write("/userdata/roms/tools/demo/launch.sh", []byte("partial adoption"), 0755); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "partial adoption")
	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root, Client: rewriteClient(t, server), Now: func() time.Time { return time.Date(2026, 9, 15, 23, 2, 0, 0, time.UTC) }}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpForceReinstall, pkg); err == nil || !strings.Contains(err.Error(), "parse gamelist") {
		t.Fatalf("expected recovered transaction followed by transactional failure, got %v", err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "before crash")
	assertRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList><broken></gameList>")
	assertMissing(t, root, "userdata/system/knulli-app-store/installed/org.example.demo.json")
	backups, _ := filepath.Glob(filepath.Join(root, "userdata/system/knulli-app-store/recovery-backups/org.example.demo/*"))
	if len(backups) != 0 {
		t.Fatalf("rolled-back recovery backup survived: %v", backups)
	}
}

func TestLockedOperationRecoversCrashedTransaction(t *testing.T) {
	root := t.TempDir()
	guard, err := safefs.NewGuard(root, []string{managerPath})
	if err != nil {
		t.Fatal(err)
	}
	managerHost, err := guard.Resolve(managerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(managerHost, 0700); err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/system/knulli-app-store/existing", "before")
	tx, err := safefs.Begin(guard, managerHost)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Write(managerPath+"/existing", []byte("after"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tx.Write(managerPath+"/crashed", []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/system/knulli-app-store/existing", "after")
	assertRootFile(t, root, "userdata/system/knulli-app-store/crashed", "partial")

	asset := zipBytes(t, map[string]string{"launch.sh": "reviewed launcher"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/system/knulli-app-store/existing", "before")
	if _, err := os.Stat(filepath.Join(root, "userdata/system/knulli-app-store/crashed")); !os.IsNotExist(err) {
		t.Fatalf("crashed file survived recovery: %v", err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "reviewed launcher")
}

func TestRecoveryStatusDistinguishesInterruptedAndActiveTransactions(t *testing.T) {
	root := t.TempDir()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", zipBytes(t, map[string]string{"launch.sh": "reviewed"}), "1.0.0")
	writeRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "before")
	guard, err := safefs.NewGuard(root, []string{managerPath, pkg.Install.Destination})
	if err != nil {
		t.Fatal(err)
	}
	managerHost, err := guard.Resolve(managerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(managerHost, 0700); err != nil {
		t.Fatal(err)
	}
	tx, err := safefs.Begin(guard, managerHost)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Write(pkg.Install.Destination+"/launch.sh", []byte("partial"), 0755); err != nil {
		t.Fatal(err)
	}
	manager := Manager{Root: root}
	status, err := manager.RecoveryStatus(pkg)
	if err != nil || !status.ForceAllowed || status.Active || !strings.Contains(status.Reason, "Interrupted") {
		t.Fatalf("stale transaction status = %#v, %v", status, err)
	}
	lock, err := acquireLock(filepath.Join(managerHost, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseLock(lock)
	status, err = manager.RecoveryStatus(pkg)
	if err != nil || status.ForceAllowed || !status.Active || status.Reason != "another package operation is active" {
		t.Fatalf("active transaction status = %#v, %v", status, err)
	}
}

func TestCandidateCannotBeInstalled(t *testing.T) {
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", []byte("x"), "1.0.0")
	pkg.Review.Status = "candidate"
	pkg.Compatibility = nil
	pkg.Install = nil
	for _, op := range []Op{OpInstall, OpAdopt, OpUpdate, OpRepair, OpForceReinstall} {
		if _, err := (Manager{Root: t.TempDir()}).Apply(context.Background(), op, pkg); err == nil || !strings.Contains(err.Error(), "candidate") {
			t.Fatalf("expected candidate rejection for %s, got %v", op, err)
		}
	}
}

func TestEmbeddedArchiveLifecycleDoesNotRunInstaller(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(gz)
	for _, file := range []struct{ name, body string }{{"launch.sh", "reviewed launcher"}, {"config.ini", "default"}} {
		if err := tw.WriteHeader(&tar.Header{Name: file.name, Mode: 0644, Size: int64(len(file.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(file.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	sentinel := filepath.Join(root, "installer-was-run")
	prefix := "#!/bin/sh\ntouch '" + sentinel + "'\nexit 1\nPAYLOAD\n"
	asset := []byte(prefix + base64.StdEncoding.EncodeToString(compressed.Bytes()))
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.sh", asset, "1.0.0")
	pkg.Release.Format, pkg.Release.Base64Offset = "tar.gz", int64(len(prefix))
	pkg.Release.InstalledSize = int64(len("reviewed launcher") + len("default"))
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	for _, op := range []Op{OpInstall, OpRepair, OpUpdate} {
		if op == OpUpdate {
			pkg.Version = "2.0.0"
		}
		if _, err := manager.Apply(context.Background(), op, pkg); err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		assertRootFile(t, root, "userdata/roms/tools/demo/launch.sh", "reviewed launcher")
		if status, err := manager.Status(pkg.ID); err != nil || !status.Healthy {
			t.Fatalf("%s left an unhealthy installation: %#v, %v", op, status, err)
		}
		if op != OpInstall {
			assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user settings")
		}
		writeRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user settings")
	}
	if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
		t.Fatal(err)
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/config.ini", "user settings")
	assertMissing(t, root, "userdata/roms/tools/demo/launch.sh")
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("installer prefix was executed: %v", err)
	}
}

func TestApplyRejectsUnsupportedOperation(t *testing.T) {
	pkg := testPackage("https://example.com/releases/download/v1/demo.zip", []byte("x"), "1.0.0")
	_, err := (Manager{}).WithPlatform(testPlatform()).Apply(context.Background(), Op("uninstall"), pkg)
	if err == nil || !strings.Contains(err.Error(), "unsupported lifecycle operation") {
		t.Fatalf("expected unsupported operation rejection, got %v", err)
	}
}

func TestWithPlatformCopiesSlices(t *testing.T) {
	info := testPlatform().WithCandidates([]platform.ResolutionCandidate{{Source: "framebuffer", Width: 640, Height: 480}})
	manager := (Manager{}).WithPlatform(info)
	info.Dependencies[0] = "mutated"
	candidates := info.ResolutionCandidates()
	candidates[0].Source = "mutated"
	bound := manager.Platform()
	if bound.Dependencies[0] == "mutated" || bound.ResolutionCandidates()[0].Source == "mutated" {
		t.Fatalf("bound platform aliases caller slices: %#v", bound)
	}
}

func testPackage(url string, asset []byte, version string) manifest.Package {
	digest := sha256.Sum256(asset)
	installedSize := int64(0)
	reader, err := zip.NewReader(bytes.NewReader(asset), int64(len(asset)))
	if err == nil {
		for _, file := range reader.File {
			installedSize += int64(file.UncompressedSize64)
		}
	}
	if installedSize == 0 {
		installedSize = 1
	}
	return manifest.Package{
		Schema: manifest.SchemaV1, ID: "org.example.demo", Name: "Demo", Version: version,
		Type: "utility", Summary: "Test fixture.", Repository: "https://github.com/example/demo", License: "MIT",
		Review:        manifest.Review{Status: "installable"},
		Release:       &manifest.Release{URL: url, SHA256: hex.EncodeToString(digest[:]), Size: int64(len(asset)), InstalledSize: installedSize, Format: "zip", Immutable: true},
		Compatibility: &manifest.Compatibility{Firmware: "knulli", MinimumVersion: "2025.1", Architectures: []string{"aarch64"}, ABIs: []string{"linux-aarch64-glibc"}, Dependencies: []string{"sdl2"}, Devices: []string{"h700"}, Resolutions: []string{"640x480"}},
		Install: &manifest.Install{
			Destination: "/userdata/roms/tools/demo", Launcher: "launch.sh", Preserve: []string{"config.ini"},
			AllowedWritePaths: []string{"/userdata/roms/tools/demo", "/userdata/roms/tools/gamelist.xml"},
			Menu:              &manifest.Menu{Gamelist: "/userdata/roms/tools/gamelist.xml", Path: "./demo/launch.sh", Name: "Demo", Description: "Fixture utility."},
		},
	}
}

func TestAdditionalMenuLifecyclePreservesSavedState(t *testing.T) {
	for _, update := range []bool{false, true} {
		t.Run(fmt.Sprint("update=", update), func(t *testing.T) {
			root := t.TempDir()
			asset := zipBytes(t, map[string]string{"launch.sh": "settings launcher", "Play Random Game.sh": "direct launcher"})
			server := serveAsset(t, asset)
			defer server.Close()
			pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
			pkg.Install.Preserve = []string{"state"}
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
			if update {
				if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
					t.Fatal(err)
				}
				// Model the installed-state format written by the old Store.
				stateHost := filepath.Join(root, strings.TrimPrefix(statePath(pkg.ID), "/"))
				data, err := os.ReadFile(stateHost)
				if err != nil {
					t.Fatal(err)
				}
				var legacy map[string]json.RawMessage
				if err := json.Unmarshal(data, &legacy); err != nil {
					t.Fatal(err)
				}
				delete(legacy, "menu_ownership")
				data, err = json.Marshal(legacy)
				if err != nil {
					t.Fatal(err)
				}
				writeRootFile(t, root, strings.TrimPrefix(statePath(pkg.ID), "/"), string(data))
			}
			saveSettings := func() {
				writeRootFile(t, root, "userdata/roms/tools/demo/state/settings.json", `{"system":"snes","favorites":true,"yolo":true}`)
				writeRootFile(t, root, "userdata/roms/tools/demo/state/nested/history", "preserve me")
			}
			if update {
				saveSettings()
			}
			pkg.Install.AdditionalMenus = []manifest.Menu{{Gamelist: "/userdata/roms/tools/gamelist.xml", Path: "./demo/Play Random Game.sh", Name: "Play Random Game"}}
			pkg.Version = "2.0.0"
			pkg.Install.Executables = []string{"launch.sh", "Play Random Game.sh"}
			op := OpInstall
			if update {
				op = OpUpdate
			}
			if _, err := manager.Apply(context.Background(), op, pkg); err != nil {
				t.Fatal(err)
			}
			if !update {
				saveSettings()
			}
			menuPath := filepath.Join(root, "userdata/roms/tools/gamelist.xml")
			assertMenus := func(want int) {
				t.Helper()
				data, err := os.ReadFile(menuPath)
				if err != nil || strings.Count(string(data), "<game>") != want {
					t.Fatalf("want %d menu entries, got %s (%v)", want, data, err)
				}
			}
			assertMenus(2)
			writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList></gameList>")
			writeRootFile(t, root, "userdata/roms/tools/demo/Play Random Game.sh", "damaged")
			if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
				t.Fatal(err)
			}
			assertMenus(2)
			assertRootFile(t, root, "userdata/roms/tools/demo/Play Random Game.sh", "direct launcher")
			extra := pkg.Install.AdditionalMenus
			pkg.Install.AdditionalMenus = nil
			pkg.Version = "3.0.0"
			if _, err := manager.Apply(context.Background(), OpUpdate, pkg); err != nil {
				t.Fatal(err)
			}
			assertMenus(1)
			pkg.Install.AdditionalMenus = extra
			pkg.Version = "4.0.0"
			if _, err := manager.Apply(context.Background(), OpUpdate, pkg); err != nil {
				t.Fatal(err)
			}
			assertMenus(2)
			if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
				t.Fatal(err)
			}
			assertMenus(0)
			assertRootFile(t, root, "userdata/roms/tools/demo/state/settings.json", `{"system":"snes","favorites":true,"yolo":true}`)
			assertRootFile(t, root, "userdata/roms/tools/demo/state/nested/history", "preserve me")
		})
	}
}

func TestAdditionalMenusKeepSharedAndUserEditedEntries(t *testing.T) {
	for _, edit := range []string{"shared", "name", "history"} {
		t.Run(edit, func(t *testing.T) {
			shared := edit == "shared"
			root := t.TempDir()
			asset := zipBytes(t, map[string]string{"launch.sh": "settings", "play.sh": "direct"})
			server := serveAsset(t, asset)
			defer server.Close()
			pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
			pkg.Install.AdditionalMenus = []manifest.Menu{{Gamelist: pkg.Install.Menu.Gamelist, Path: "./demo/play.sh", Name: "Play"}}
			entry := "<game><path>./demo/play.sh</path><name>Play</name><playcount>7</playcount></game>"
			if shared {
				writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", "<gameList>"+entry+"</gameList>")
			}
			manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
			if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
				t.Fatal(err)
			}
			menuHost := filepath.Join(root, "userdata/roms/tools/gamelist.xml")
			if !shared {
				data, err := os.ReadFile(menuHost)
				if err != nil {
					t.Fatal(err)
				}
				name := "Play"
				if edit == "name" {
					name = "My choice"
				}
				writeRootFile(t, root, "userdata/roms/tools/gamelist.xml", strings.Replace(string(data), "<name>Play</name>", "<name>"+name+"</name><playcount>7</playcount>", 1))
			}
			if _, err := manager.Apply(context.Background(), OpRepair, pkg); err != nil {
				t.Fatal(err)
			}
			if _, err := manager.Uninstall(context.Background(), pkg.ID); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(menuHost)
			if err != nil || strings.Count(string(data), "<game>") != 1 || !strings.Contains(string(data), "./demo/play.sh") || !strings.Contains(string(data), "<playcount>7</playcount>") {
				t.Fatalf("shared/modified entry was lost: %s (%v)", data, err)
			}
			if edit == "name" && !strings.Contains(string(data), "My choice") {
				t.Fatal("user's menu name was overwritten")
			}
		})
	}
}

func TestAdditionalMenuFailureRollsBackTheWholeUpdate(t *testing.T) {
	root := t.TempDir()
	asset := zipBytes(t, map[string]string{"launch.sh": "settings", "play.sh": "direct"})
	server := serveAsset(t, asset)
	defer server.Close()
	pkg := testPackage("https://github.com/example/demo/releases/download/v1/demo.zip", asset, "1.0.0")
	manager := Manager{Root: root, Client: rewriteClient(t, server)}.WithPlatform(testPlatform())
	if _, err := manager.Apply(context.Background(), OpInstall, pkg); err != nil {
		t.Fatal(err)
	}
	stateHost := filepath.Join(root, strings.TrimPrefix(statePath(pkg.ID), "/"))
	beforeState, err := os.ReadFile(stateHost)
	if err != nil {
		t.Fatal(err)
	}
	menuHost := filepath.Join(root, "userdata/roms/tools/gamelist.xml")
	beforeMenu, err := os.ReadFile(menuHost)
	if err != nil {
		t.Fatal(err)
	}
	writeRootFile(t, root, "userdata/roms/tools/demo/play.sh", "pre-update bytes")
	writeRootFile(t, root, "userdata/roms/tools/broken.xml", "not XML")
	pkg.Version = "2.0.0"
	pkg.Install.Menu.Name = "Updated settings"
	pkg.Install.AllowedWritePaths = append(pkg.Install.AllowedWritePaths, "/userdata/roms/tools/broken.xml")
	pkg.Install.AdditionalMenus = []manifest.Menu{{Gamelist: "/userdata/roms/tools/broken.xml", Path: "./demo/play.sh", Name: "Play"}}
	if _, err := manager.Apply(context.Background(), OpUpdate, pkg); err == nil {
		t.Fatal("malformed second gamelist did not fail the update")
	}
	assertRootFile(t, root, "userdata/roms/tools/demo/play.sh", "pre-update bytes")
	assertRootFile(t, root, "userdata/roms/tools/gamelist.xml", string(beforeMenu))
	assertRootFile(t, root, strings.TrimPrefix(statePath(pkg.ID), "/"), string(beforeState))
	assertRootFile(t, root, "userdata/roms/tools/broken.xml", "not XML")
}

func testPlatform() platform.Info {
	return platform.Info{Firmware: "knulli", Version: "2025.2", Arch: "aarch64", ABI: "linux-aarch64-glibc", GLIBCVersion: "2.40", Dependencies: []string{"sdl2", "sdl2-image", "sdl2-ttf", "libc", "libresolv", "libpthread"}, Device: "h700", Resolution: "640x480"}
}

func serveAsset(t *testing.T, asset []byte) *httptest.Server {
	t.Helper()
	return httptest.NewTLSServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", strconv.Itoa(len(asset)))
		writer.Write(asset)
	}))
}

type rewriteTransport struct {
	base   http.RoundTripper
	scheme string
	host   string
}

func (transport rewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.URL.Scheme = transport.scheme
	clone.URL.Host = transport.host
	clone.Host = transport.host
	return transport.base.RoundTrip(clone)
}

func rewriteClient(t *testing.T, server *httptest.Server) *http.Client {
	t.Helper()
	client := server.Client()
	parts := strings.SplitN(strings.TrimPrefix(server.URL, "https://"), "/", 2)
	client.Transport = rewriteTransport{base: client.Transport, scheme: "https", host: parts[0]}
	return client
}

func zipBytes(t *testing.T, files map[string]string) []byte {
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

type zipFixture struct {
	body string
	mode os.FileMode
}

func zipBytesWithModes(t *testing.T, files map[string]zipFixture) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, fixture := range files {
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		header.SetMode(fixture.mode)
		entry, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(entry, fixture.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func writeRootFile(t *testing.T, root, relative, body string) {
	t.Helper()
	path := filepath.Join(root, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func assertRootFile(t *testing.T, root, relative, expected string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, relative))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != expected {
		t.Fatalf("%s = %q, expected %q", relative, data, expected)
	}
}

func assertMissing(t *testing.T, root, relative string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(root, relative)); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be absent, got %v", relative, err)
	}
}

func assertContains(t *testing.T, root, relative, wanted string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, relative))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), wanted) {
		t.Fatalf("%s does not contain %q:\n%s", relative, wanted, data)
	}
}

func assertNotContains(t *testing.T, root, relative, unwanted string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, relative))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), unwanted) {
		t.Fatalf("%s contains %q:\n%s", relative, unwanted, data)
	}
}
