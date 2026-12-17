// snapd's assertstest package, used to sign the test assertions, generates
// small RSA keys which Go rejects by default. This only affects the test
// binary.
//
//go:debug rsa1024min=0

package statemachine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/snapcore/snapd/asserts"
	"github.com/snapcore/snapd/asserts/assertstest"
	"github.com/snapcore/snapd/asserts/snapasserts"
	"github.com/snapcore/snapd/asserts/sysdb"
	"github.com/snapcore/snapd/asserts/systestkeys"
	"github.com/snapcore/snapd/image"
	"github.com/snapcore/snapd/snap"
	"github.com/snapcore/snapd/snap/naming"
	"github.com/snapcore/snapd/snap/squashfs"
	fakestore "github.com/snapcore/snapd/tests/lib/fakestore/store"

	"github.com/canonical/ubuntu-image/internal/helper"
	"github.com/canonical/ubuntu-image/internal/testhelper"
)

// The tests in this file build a snap image, offline, from a model that
// references a validation-set which pins a snap component to an exact
// revision. They drive ubuntu-image's real prepare_image state (and so the
// vendored snapd image.Prepare/seedwriter code) against snapd's own fake
// store, with every assertion properly signed by the snapd test keys. No
// network access or real store accounts are needed.
//
// They guard against a regression of the snapd bug fixed by
// https://github.com/canonical/snapd/pull/17650, where seedwriter never
// reported the components it had downloaded when checking validation-sets.
// As a result ubuntu-image always failed with "missing required components",
// even when the components had been fetched at exactly the required
// revision.
//
// Note that snapd does not select component revisions from validation-sets.
// It pins the snap revision from the validation-set, and then downloads
// whichever component revisions the store pairs with that snap revision.
// The components are only compared against the validation-sets afterwards,
// by the final check, which fails the build on any mismatch. These tests
// cover that check. They do not cover any selection of component revisions.

const (
	// the fake store signs with the snapd test store key, which
	// belongs to this account
	vsTestStoreAuthority = "testrootorg"
	// the brand of the model and validation-set
	vsTestBrand = "vs-brand"

	vsTestSnapRev = 21
	vsTestCompRev = 22
)

// fake snap-ids, 32 characters as the real store uses. snapd must use its
// well-known id, as seedwriter identifies the system snap by it.
var vsTestSnapIDs = map[string]string{
	"snapd":           naming.WellKnownSnapID("snapd"),
	"core20":          "vstestcore20idxxxxxxxxxxxxxxxxxx",
	"pc-kernel":       "vstestpckernelidxxxxxxxxxxxxxxxx",
	"pc":              "vstestpcidxxxxxxxxxxxxxxxxxxxxxx",
	"test-comps-snap": "vstestcompssnapidxxxxxxxxxxxxxxx",
}

const vsTestGadgetYaml = `volumes:
  pc:
    bootloader: grub
    structure:
      - name: ubuntu-seed
        role: system-seed
        type: EF,C12A7328-F81F-11D2-BA4B-00A0C93EC93B
        size: 100M
      - name: ubuntu-data
        role: system-data
        type: 83,0FC63DAF-8483-4772-8E79-3D69D8477DE4
        size: 200M
`

// vsTestStore is a running fake store, populated with signed snaps,
// components and assertions, and a model assertion file that uses it
type vsTestStore struct {
	modelPath string
}

// buildContainer builds a squashfs snap or component at path with the
// given files (relative path -> content)
func buildContainer(t *testing.T, path, snapType string, files map[string]string) {
	t.Helper()
	srcDir := t.TempDir()
	for name, content := range files {
		fn := filepath.Join(srcDir, name)
		if err := os.MkdirAll(filepath.Dir(fn), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fn, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := squashfs.New(path).Build(srcDir, &squashfs.BuildOpts{SnapType: snapType}); err != nil {
		t.Fatalf("cannot build %s: %v", path, err)
	}
}

func signAndWrite(t *testing.T, db *assertstest.SigningDB, dir, fname string, typ *asserts.AssertionType, headers map[string]any) asserts.Assertion {
	t.Helper()
	headers["authority-id"] = db.AuthorityID
	if _, ok := headers["timestamp"]; !ok {
		headers["timestamp"] = time.Now().UTC().Format(time.RFC3339)
	}
	a, err := db.Sign(typ, headers, nil, "")
	if err != nil {
		t.Fatalf("cannot sign %s: %v", typ.Name, err)
	}
	if err := os.WriteFile(filepath.Join(dir, fname), asserts.Encode(a), 0o600); err != nil {
		t.Fatal(err)
	}
	return a
}

// setupValidationSetComponentsStore creates and starts a fake store, which
// is shut down when the test finishes. The store offers test-comps-snap at
// revision vsTestSnapRev, with its comp1 component at vsTestCompRev. The
// model requires test-comps-snap and comp1, and enforces a validation-set
// that requires them at snapRev/compRev respectively. snapRev and compRev
// must either both be set, or both be 0 to leave the revisions out of the
// validation-set, so that any revision is allowed, as a validation-set
// cannot pin only one of them.
func setupValidationSetComponentsStore(t *testing.T, snapRev, compRev int) *vsTestStore {
	t.Helper()

	// trust the snapd test root of trust, which signs the fake store's
	// keys, for the duration of the test. The image package captures the
	// trusted set at init, so it needs to be told separately.
	t.Cleanup(sysdb.InjectTrusted(systestkeys.Trusted))
	t.Cleanup(image.MockTrusted(sysdb.Trusted()))

	storePrivKey, _ := assertstest.ReadPrivKey(systestkeys.TestStorePrivKey)
	storeDB := assertstest.NewSigningDB(vsTestStoreAuthority, storePrivKey)

	storeDir := t.TempDir()
	assertsDir := filepath.Join(storeDir, "asserts")
	if err := os.MkdirAll(assertsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// a brand account, with a key vouched for by the store
	brandPrivKey, _ := assertstest.GenerateKey(752)
	brandAcct := assertstest.NewAccount(storeDB, vsTestBrand, map[string]any{
		"account-id": vsTestBrand,
		"validation": "verified",
	}, "")
	brandAcctKey := assertstest.NewAccountKey(storeDB, brandAcct, nil, brandPrivKey.PublicKey(), "")
	for fname, a := range map[string]asserts.Assertion{
		"brand.account":     brandAcct,
		"brand.account-key": brandAcctKey,
	} {
		if err := os.WriteFile(filepath.Join(assertsDir, fname), asserts.Encode(a), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	brandDB := assertstest.NewSigningDB(vsTestBrand, brandPrivKey)

	type testSnap struct {
		name     string
		snapType string
		rev      int
		yaml     string
		files    map[string]string
	}
	snaps := []testSnap{
		{
			name: "snapd", snapType: "snapd", rev: 1,
			yaml:  "name: snapd\ntype: snapd\nversion: 1.0\n",
			files: map[string]string{"usr/lib/snapd/info": "VERSION=2.80\n"},
		},
		{
			name: "core20", snapType: "base", rev: 1,
			yaml: "name: core20\ntype: base\nversion: 1.0\n",
		},
		{
			name: "pc-kernel", snapType: "kernel", rev: 1,
			yaml:  "name: pc-kernel\ntype: kernel\nversion: 1.0\n",
			files: map[string]string{"snapd-info": "VERSION=2.80\n"},
		},
		{
			name: "pc", snapType: "gadget", rev: 1,
			yaml: "name: pc\ntype: gadget\nbase: core20\nversion: 1.0\n",
			files: map[string]string{
				"grub.conf":          "# boot grub.cfg\n",
				"grub-recovery.conf": "# recovery grub.cfg\n",
				"meta/gadget.yaml":   vsTestGadgetYaml,
			},
		},
		{
			name: "test-comps-snap", snapType: "app", rev: vsTestSnapRev,
			yaml: `name: test-comps-snap
type: app
base: core20
version: 1.0
components:
  comp1:
    type: standard
  comp2:
    type: standard
`,
		},
	}

	for _, sn := range snaps {
		files := map[string]string{"meta/snap.yaml": sn.yaml}
		for k, v := range sn.files {
			files[k] = v
		}
		snapPath := filepath.Join(storeDir, fmt.Sprintf("%s_%d.snap", sn.name, sn.rev))
		buildContainer(t, snapPath, sn.snapType, files)

		digest, size, err := asserts.SnapFileSHA3_384(snapPath)
		if err != nil {
			t.Fatal(err)
		}
		signAndWrite(t, storeDB, assertsDir, sn.name+".snap-declaration", asserts.SnapDeclarationType, map[string]any{
			"series":       "16",
			"snap-id":      vsTestSnapIDs[sn.name],
			"snap-name":    sn.name,
			"publisher-id": vsTestBrand,
		})
		signAndWrite(t, storeDB, assertsDir, sn.name+".snap-revision", asserts.SnapRevisionType, map[string]any{
			"snap-id":       vsTestSnapIDs[sn.name],
			"snap-sha3-384": digest,
			"snap-size":     fmt.Sprintf("%d", size),
			"snap-revision": fmt.Sprintf("%d", sn.rev),
			"developer-id":  vsTestBrand,
		})
	}

	// comp1 of test-comps-snap, published at vsTestCompRev and paired with
	// the vsTestSnapRev snap revision
	compPath := filepath.Join(storeDir, fmt.Sprintf("test-comps-snap+comp1_%d.comp", vsTestCompRev))
	buildContainer(t, compPath, "", map[string]string{
		"meta/component.yaml": "component: test-comps-snap+comp1\ntype: standard\nversion: 1.0\n",
	})
	compDigest, compSize, err := asserts.SnapFileSHA3_384(compPath)
	if err != nil {
		t.Fatal(err)
	}
	signAndWrite(t, storeDB, assertsDir, "comp1.snap-resource-revision", asserts.SnapResourceRevisionType, map[string]any{
		"snap-id":           vsTestSnapIDs["test-comps-snap"],
		"resource-name":     "comp1",
		"resource-sha3-384": compDigest,
		"resource-size":     fmt.Sprintf("%d", compSize),
		"resource-revision": fmt.Sprintf("%d", vsTestCompRev),
		"developer-id":      vsTestBrand,
	})
	signAndWrite(t, storeDB, assertsDir, "comp1.snap-resource-pair", asserts.SnapResourcePairType, map[string]any{
		"snap-id":           vsTestSnapIDs["test-comps-snap"],
		"resource-name":     "comp1",
		"resource-revision": fmt.Sprintf("%d", vsTestCompRev),
		"snap-revision":     fmt.Sprintf("%d", vsTestSnapRev),
		"developer-id":      vsTestBrand,
	})

	// the validation-set requires test-comps-snap and its comp1
	// component, optionally pinning their revisions
	compConstraints := map[string]any{"presence": "required"}
	if compRev != 0 {
		compConstraints["revision"] = fmt.Sprintf("%d", compRev)
	}
	snapConstraints := map[string]any{
		"name":       "test-comps-snap",
		"id":         vsTestSnapIDs["test-comps-snap"],
		"presence":   "required",
		"components": map[string]any{"comp1": compConstraints},
	}
	if snapRev != 0 {
		snapConstraints["revision"] = fmt.Sprintf("%d", snapRev)
	}
	signAndWrite(t, brandDB, assertsDir, "comps-set.validation-set", asserts.ValidationSetType, map[string]any{
		"series":     "16",
		"account-id": vsTestBrand,
		"name":       "comps-set",
		"sequence":   "1",
		"snaps":      []any{snapConstraints},
	})

	// the model requires comp1 itself, and enforces the validation-set
	modelPath := filepath.Join(t.TempDir(), "model.assert")
	signAndWrite(t, brandDB, filepath.Dir(modelPath), filepath.Base(modelPath), asserts.ModelType, map[string]any{
		"series":       "16",
		"brand-id":     vsTestBrand,
		"model":        "vs-components-test",
		"architecture": "amd64",
		"base":         "core20",
		"grade":        "signed",
		"snaps": []any{
			map[string]any{"name": "pc-kernel", "id": vsTestSnapIDs["pc-kernel"], "type": "kernel"},
			map[string]any{"name": "pc", "id": vsTestSnapIDs["pc"], "type": "gadget"},
			map[string]any{"name": "snapd", "id": vsTestSnapIDs["snapd"], "type": "snapd"},
			map[string]any{"name": "core20", "id": vsTestSnapIDs["core20"], "type": "base"},
			map[string]any{
				"name": "test-comps-snap",
				"id":   vsTestSnapIDs["test-comps-snap"],
				"components": map[string]any{
					"comp1": "required",
				},
			},
		},
		"validation-sets": []any{
			map[string]any{
				"account-id": vsTestBrand,
				"name":       "comps-set",
				"mode":       "enforce",
			},
		},
	})

	sto := fakestore.NewStore(storeDir, "127.0.0.1:0", false)
	if err := sto.Start(); err != nil {
		t.Fatalf("cannot start fake store: %v", err)
	}
	t.Cleanup(func() {
		if err := sto.Stop(); err != nil {
			t.Errorf("cannot stop fake store: %v", err)
		}
	})
	t.Setenv("UBUNTU_STORE_URL", sto.URL())

	return &vsTestStore{modelPath: modelPath}
}

// runPrepareImage runs the snap state machine through prepare_image using
// the given model and --validation value, returning the error from Run()
// and the state machine (so the caller can inspect and tear it down)
func runPrepareImage(t *testing.T, modelPath, validation string) (*SnapStateMachine, error) {
	t.Helper()
	asserter := helper.Asserter{T: t}

	var stateMachine SnapStateMachine
	stateMachine.commonFlags, stateMachine.stateMachineFlags = helper.InitCommonOpts()
	stateMachine.parent = &stateMachine
	stateMachine.Args.ModelAssertion = modelPath
	workDir, err := os.MkdirTemp(testhelper.DefaultTmpDir, "ubuntu-image-")
	asserter.AssertErrNil(err, true)
	t.Cleanup(func() { os.RemoveAll(workDir) })
	stateMachine.stateMachineFlags.WorkDir = workDir
	stateMachine.stateMachineFlags.Thru = "prepare_image"
	stateMachine.commonFlags.OutputDir = t.TempDir()
	stateMachine.commonFlags.Validation = validation

	err = stateMachine.Setup()
	asserter.AssertErrNil(err, true)

	return &stateMachine, stateMachine.Run()
}

// TestValidationSetComponents checks that an image can be built from a model
// with an enforced validation-set that requires a component, and that the
// component ends up in the seed. This covers a validation-set that pins the
// snap and component revisions (matching the revisions the store provides),
// and one that only requires them to be present, at any revision. These are
// the only two possibilities: a validation-set that pins a snap revision
// must also pin the revisions of its required components, and one that
// does not pin the snap revision cannot pin component revisions. The
// pinned case is also run without --validation, to check that the default
// still enforces validation-sets, and so still checks components.
func TestValidationSetComponents(t *testing.T) {
	testCases := []struct {
		name       string
		snapRev    int
		compRev    int
		validation string
	}{
		{"pinned revisions, default validation enforces", vsTestSnapRev, vsTestCompRev, ""},
		{"pinned revisions, enforced validation", vsTestSnapRev, vsTestCompRev, "enforce"},
		{"any snap and component revision", 0, 0, "enforce"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			asserter := helper.Asserter{T: t}
			restoreCWD := testhelper.SaveCWD()
			defer restoreCWD()

			sto := setupValidationSetComponentsStore(t, tc.snapRev, tc.compRev)

			stateMachine, err := runPrepareImage(t, sto.modelPath, tc.validation)
			asserter.AssertErrNil(err, true)

			seedSnaps := filepath.Join(stateMachine.tempDirs.unpack, "system-seed", "snaps")
			for _, fname := range []string{
				fmt.Sprintf("test-comps-snap_%d.snap", vsTestSnapRev),
				fmt.Sprintf("test-comps-snap+comp1_%d.comp", vsTestCompRev),
			} {
				if _, err := os.Stat(filepath.Join(seedSnaps, fname)); err != nil {
					t.Errorf("expected %s in the seed: %v", fname, err)
				}
			}
			// comp2 is neither required by the model nor the
			// validation-set, so must not be seeded
			matches, err := filepath.Glob(filepath.Join(seedSnaps, "test-comps-snap+comp2_*.comp"))
			asserter.AssertErrNil(err, true)
			if len(matches) != 0 {
				t.Errorf("unexpected comp2 in the seed: %v", matches)
			}

			err = stateMachine.Teardown()
			asserter.AssertErrNil(err, true)
		})
	}
}

// TestValidationSetComponentsWrongRevision is a guard for the test above. The
// validation-set requires a component revision that the store does not
// provide. snapd still downloads the revision the store offers, as it does
// not select component revisions from validation-sets, but the final
// validation-set check must detect the mismatch and fail the build. This
// stops the test above from passing because components were dropped from
// the check altogether.
func TestValidationSetComponentsWrongRevision(t *testing.T) {
	restoreCWD := testhelper.SaveCWD()
	defer restoreCWD()

	sto := setupValidationSetComponentsStore(t, vsTestSnapRev, vsTestCompRev+1)

	stateMachine, err := runPrepareImage(t, sto.modelPath, "enforce")
	if err == nil {
		if teardownErr := stateMachine.Teardown(); teardownErr != nil {
			t.Fatalf("cannot tear down the state machine: %v", teardownErr)
		}
		t.Fatal("expected building the image to fail, but it succeeded")
	}
	// the component must be reported at the wrong revision, rather than
	// missing, which is how the old snapd failed this case too
	var vsErr *snapasserts.ValidationSetsValidationError
	if !errors.As(err, &vsErr) {
		t.Fatalf("expected a validation-set error, got: %v", err)
	}
	compErr := vsErr.ComponentErrors["test-comps-snap"]
	if compErr == nil || compErr.WrongRevisionComponents["comp1"] == nil {
		t.Errorf("expected comp1 to be at the wrong revision, got: %v", err)
	}
	if compErr != nil && len(compErr.MissingComponents) != 0 {
		t.Errorf("expected no missing components, got: %v", err)
	}
	// the hint explaining why ubuntu-image cannot resolve this itself
	if !strings.Contains(err.Error(), "component revisions are not selected from validation-sets") {
		t.Errorf("expected the component hint, got: %v", err)
	}
}

// TestValidationSetComponentsHint checks that the hint explaining that
// component revisions are not selected from validation-sets is only added
// when the validation-set check failed because of components.
func TestValidationSetComponentsHint(t *testing.T) {
	const hint = "component revisions are not selected from validation-sets"

	testCases := []struct {
		name       string
		prepareErr error
		expectHint bool
	}{
		{
			name: "component validation error",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"test-comps-snap": {
						WrongRevisionComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(23): {"vs-brand/comps-set"}},
						},
					},
				},
			},
			expectHint: true,
		},
		{
			name: "missing component",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"test-comps-snap": {
						MissingComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(22): {"vs-brand/comps-set"}},
						},
					},
				},
			},
			expectHint: true,
		},
		{
			// the components of a missing snap are reported as missing
			// too, but the snap is the problem, not its components
			name: "components of a missing snap",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				MissingSnaps: map[string]map[snap.Revision][]string{
					"test-comps-snap": {snap.R(21): {"vs-brand/comps-set"}},
				},
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"test-comps-snap": {
						MissingComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(22): {"vs-brand/comps-set"}},
						},
					},
				},
			},
			expectHint: false,
		},
		{
			// an invalid component needs removing, which the hint
			// does not help with
			name: "invalid component",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"test-comps-snap": {
						InvalidComponents: map[string][]string{
							"comp1": {"vs-brand/comps-set"},
						},
					},
				},
			},
			expectHint: false,
		},
		{
			// the snap itself is invalid, so it must be removed. The
			// component errors are a consequence of that.
			name: "components of an invalid snap",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				InvalidSnaps: map[string][]string{
					"test-comps-snap": {"vs-brand/comps-set"},
				},
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"test-comps-snap": {
						MissingComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(22): {"vs-brand/comps-set"}},
						},
					},
				},
			},
			expectHint: false,
		},
		{
			// the snap itself is at the wrong revision, so it must be
			// refreshed. The component errors are a consequence of that.
			name: "components of a snap at the wrong revision",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				WrongRevisionSnaps: map[string]map[snap.Revision][]string{
					"test-comps-snap": {snap.R(21): {"vs-brand/comps-set"}},
				},
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"test-comps-snap": {
						MissingComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(22): {"vs-brand/comps-set"}},
						},
					},
				},
			},
			expectHint: false,
		},
		{
			// a component error for a snap with no snap-level error still
			// gets the hint, even if another snap has a snap-level error
			name: "component error alongside another snap's error",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				MissingSnaps: map[string]map[snap.Revision][]string{
					"other-snap": {snap.R(1): {"vs-brand/comps-set"}},
				},
				ComponentErrors: map[string]*snapasserts.ValidationSetsComponentValidationError{
					"other-snap": {
						MissingComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(2): {"vs-brand/comps-set"}},
						},
					},
					"test-comps-snap": {
						WrongRevisionComponents: map[string]map[snap.Revision][]string{
							"comp1": {snap.R(23): {"vs-brand/comps-set"}},
						},
					},
				},
			},
			expectHint: true,
		},
		{
			name: "snap only validation error",
			prepareErr: &snapasserts.ValidationSetsValidationError{
				WrongRevisionSnaps: map[string]map[snap.Revision][]string{
					"test-comps-snap": {snap.R(21): {"vs-brand/comps-set"}},
				},
			},
			expectHint: false,
		},
		{
			name:       "other error",
			prepareErr: errors.New("some other error"),
			expectHint: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			asserter := helper.Asserter{T: t}
			restoreCWD := testhelper.SaveCWD()
			defer restoreCWD()

			imagePrepare = func(opts *image.Options) error {
				return tc.prepareErr
			}
			t.Cleanup(func() { imagePrepare = image.Prepare })

			var stateMachine SnapStateMachine
			stateMachine.commonFlags, stateMachine.stateMachineFlags = helper.InitCommonOpts()
			stateMachine.parent = &stateMachine
			stateMachine.Args.ModelAssertion = filepath.Join("testdata", "modelAssertion20")
			workDir, err := os.MkdirTemp(testhelper.DefaultTmpDir, "ubuntu-image-")
			asserter.AssertErrNil(err, true)
			t.Cleanup(func() { os.RemoveAll(workDir) })
			stateMachine.stateMachineFlags.WorkDir = workDir
			stateMachine.stateMachineFlags.Thru = "prepare_image"

			err = stateMachine.Setup()
			asserter.AssertErrNil(err, true)

			err = stateMachine.Run()
			if err == nil {
				t.Fatal("expected an error, got none")
			}
			if !strings.Contains(err.Error(), tc.prepareErr.Error()) {
				t.Errorf("expected the original error to be kept, got: %v", err)
			}
			if hasHint := strings.Contains(err.Error(), hint); hasHint != tc.expectHint {
				t.Errorf("expected hint present to be %v, got error: %v", tc.expectHint, err)
			}
		})
	}
}
