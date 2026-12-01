package catalog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRepositoryCatalogueBuildsDeterministically(t *testing.T) {
	directory := filepath.Join("..", "..", "catalogue", "packages")
	first, err := Build(directory)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Build(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Packages) != 17 || len(second.Packages) != 17 {
		t.Fatalf("expected seventeen packages, got %d and %d", len(first.Packages), len(second.Packages))
	}
	// RetSend now uses upstream releases, but its recorded approval remains
	// the maintainer's decision rather than community or device verification.
	// An empty provenance requires no approval record.
	provenance := map[string]string{
		"app.romm.grout":                             "community",
		"com.akouzoukos.apotris":                     "",
		"com.pokedaisy.pokedaisy":                    "",
		"io.github.etrnliam.grainbrick":              "",
		"io.github.freedoom.freedoom":                "",
		"io.github.garage-collective.dark-and-under": "",
		"io.github.itchio.zitch":                     "",
		"io.github.jhhoward.catacombs":               "",
		"io.github.jellydn.random-game-picker":       "maintainer",
		"io.github.jellydn.retsend":                  "maintainer",
		"io.github.kubrick89.knulli-webui":           "",
		"io.github.liminalkid.twillstudio":           "",
		"io.github.misantronic.raofflineproxy":       "community",
		"io.github.squirbie.handheld-link-cores":     "maintainer",
		"io.github.tomtombombadil.pocketcurator":     "community",
		"io.github.unitreign.playtime":               "community",
		"org.retroshelf.knulli":                      "",
	}
	experimental := 0
	verified := 0
	for index := range first.Packages {
		if first.Packages[index].ID != second.Packages[index].ID || first.Packages[index].ManifestSHA256 != second.Packages[index].ManifestSHA256 {
			t.Fatal("catalogue build is not deterministic")
		}
		if first.Packages[index].Package.Experimental() {
			experimental++
		} else if first.Packages[index].Package.Review.Status == "verified" {
			verified++
		} else if first.Packages[index].Package.Installable() {
			t.Fatalf("non-experimental package unexpectedly installable: %s", first.Packages[index].ID)
		}
		approval := first.Packages[index].Package.Review.Approval
		wanted, known := provenance[first.Packages[index].ID]
		if !known {
			t.Fatalf("unexpected package: %s", first.Packages[index].ID)
		}
		if wanted == "" {
			if approval != nil {
				t.Fatalf("unapproved package gained approval: %s", first.Packages[index].ID)
			}
		} else if approval == nil || approval.Provenance != wanted {
			t.Fatalf("unexpected approval state: %s", first.Packages[index].ID)
		}
		if pkg := first.Packages[index].Package; pkg.ID == "org.retroshelf.knulli" {
			if !pkg.Experimental() || pkg.Install == nil || !pkg.Install.UpstreamManaged || pkg.License != "" {
				t.Fatal("retroshelf must be upstream-managed and experimental without an invented license")
			}
		}
		if pkg := first.Packages[index].Package; pkg.ID == "io.github.etrnliam.grainbrick" {
			if !pkg.Experimental() || pkg.Install == nil || !pkg.Install.UpstreamManaged || pkg.License != "" {
				t.Fatal("grainbrick must be upstream-managed and experimental without an invented license")
			}
		}
	}
	if experimental != 17 || verified != 0 {
		t.Fatalf("expected seventeen experimental packages and no current device-verified release, got %d and %d", experimental, verified)
	}
}

func TestLoadRejectsChangedPackageMetadata(t *testing.T) {
	index, err := Build(filepath.Join("..", "..", "catalogue", "packages"))
	if err != nil {
		t.Fatal(err)
	}
	index.Packages[0].Package.Name = "Changed after hashing"
	data, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "index.json")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected changed package metadata to fail digest verification")
	}
}
