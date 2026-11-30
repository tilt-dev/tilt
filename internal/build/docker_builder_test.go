package build

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	typesimage "github.com/moby/moby/api/types/image"
	"github.com/moby/patternmatcher"
	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tilt-dev/tilt/internal/container"
	"github.com/tilt-dev/tilt/internal/docker"
	"github.com/tilt-dev/tilt/internal/ignore"
	"github.com/tilt-dev/tilt/internal/testutils"
	"github.com/tilt-dev/tilt/internal/testutils/tempdir"
	"github.com/tilt-dev/tilt/pkg/apis/core/v1alpha1"
)

func TestBuildKitContextDockerignoreException(t *testing.T) {
	f := tempdir.NewTempDirFixture(t)
	files := []string{
		"LICENSE",
		"include-1.txt",
		"include-2.txt",
		"index.html",
		"ignore-me/ignore-in-folder.txt",
		"package.json",
		"Gemfile.lock",
		"assets.json/asset.txt",
		"app1/package.json",
		"packages/app1/manifest-main.json",
		"apps/web/package.json",
		"apps/web/src/index.ts",
		"node_modules/@types/example/index.d.ts",
	}
	for _, file := range files {
		f.WriteFile(file, "")
	}

	tests := []struct {
		name     string
		patterns []string
		noStubs  bool
	}{
		{"issue-6393", []string{"**", "!include-*", "!index.html", "!LICENSE"}, true},
		{"root-json", []string{"**", "!*.json"}, true},
		{"blocklist", []string{"node_modules", "!Gemfile*"}, true},
		{"middle-question-plus-json", []string{"**", "!*.json", "!app?/package.json"}, false},
		{"middle-class-plus-json", []string{"**", "!*.json", "!app[12]/package.json"}, false},
		{"middle-question-and-final-star", []string{"**", "!*.json", "!packages/app?/manifest*.json"}, false},
		{"recursive", []string{"**", "!**/package.json"}, false},
		{"scoped-star", []string{"**", "!apps/*/package.json"}, false},
		{"re-excluded-directory", []string{"**", "!*.json", "assets.json"}, false},
		{"deny-all", []string{"**"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mobyMatcher, err := patternmatcher.New(tt.patterns)
			require.NoError(t, err)
			var wantFiles []string
			for _, file := range files {
				excluded, err := mobyMatcher.MatchesOrParentMatches(file)
				require.NoError(t, err)
				if !excluded {
					wantFiles = append(wantFiles, file)
				}
			}

			filter := ignore.CreateBuildContextFilter([]v1alpha1.IgnoreDef{
				{BasePath: f.Path(), Patterns: tt.patterns},
			})
			dirs, err := toDirSource(f.Path(), t.TempDir(), filter)
			require.NoError(t, err)
			contextFS, ok := dirs.LookupDir("context")
			require.True(t, ok)

			var gotFiles []string
			gotDirs := make(map[string]struct{})
			err = contextFS.Walk(context.Background(), ".", func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					gotDirs[filepath.ToSlash(path)] = struct{}{}
				} else {
					gotFiles = append(gotFiles, filepath.ToSlash(path))
				}
				return nil
			})
			require.NoError(t, err)
			require.ElementsMatch(t, wantFiles, gotFiles)
			wantDirs := make(map[string]struct{})
			for _, file := range wantFiles {
				for dir := filepath.Dir(file); dir != "."; dir = filepath.Dir(dir) {
					wantDirs[filepath.ToSlash(dir)] = struct{}{}
				}
			}
			if tt.noStubs {
				assert.Equal(t, wantDirs, gotDirs)
			} else {
				assert.Subset(t, gotDirs, wantDirs)
			}
		})
	}
}

func TestDigestAsTag(t *testing.T) {
	dig := digest.Digest("sha256:cc5f4c463f81c55183d8d737ba2f0d30b3e6f3670dbe2da68f0aac168e93fbb1")
	tag, err := digestAsTag(dig)
	if err != nil {
		t.Fatal(err)
	}

	expected := "tilt-cc5f4c463f81c551"
	if tag != expected {
		t.Errorf("Expected %s, actual: %s", expected, tag)
	}
}

func TestDigestMatchesRef(t *testing.T) {
	dig := digest.Digest("sha256:cc5f4c463f81c55183d8d737ba2f0d30b3e6f3670dbe2da68f0aac168e93fbb1")
	tag, err := digestAsTag(dig)
	if err != nil {
		t.Fatal(err)
	}

	ref, _ := container.ParseNamedTagged("windmill.build/image:" + tag)
	if !digestMatchesRef(ref, dig) {
		t.Errorf("Expected digest %s to match ref %s", dig, ref)
	}
}

func TestDigestNotMatchesRef(t *testing.T) {
	dig := digest.Digest("sha256:cc5f4c463f81c55183d8d737ba2f0d30b3e6f3670dbe2da68f0aac168e93fbb1")
	ref, _ := container.ParseNamedTagged("windmill.build/image:tilt-deadbeef")
	if digestMatchesRef(ref, dig) {
		t.Errorf("Expected digest %s to not match ref %s", dig, ref)
	}
}

func TestDigestAsTagToShort(t *testing.T) {
	dig := digest.Digest("sha256:cc")
	_, err := digestAsTag(dig)
	expected := "too short"
	if err == nil || !strings.Contains(err.Error(), expected) {
		t.Errorf("expected error %q, actual: %v", expected, err)
	}
}

func TestDigestFromSingleStepOutput(t *testing.T) {
	f := newFakeDockerBuildFixture(t)

	input := docker.ExampleBuildOutput1
	expected := digest.Digest("sha256:11cd0b38bc3ceb958ffb2f9bd70be3fb317ce7d255c8a4c3f4af30e298aa1aab")
	actual, _, err := f.b.getDigestFromBuildOutput(f.ctx, bytes.NewBuffer([]byte(input)))
	if err != nil {
		t.Fatal(err)
	}
	if actual != expected {
		t.Errorf("Expected %s, got %s", expected, actual)
	}
}

func TestDigestFromOutputV1_23(t *testing.T) {
	f := newFakeDockerBuildFixture(t)

	input := docker.ExampleBuildOutputV1_23
	expected := digest.Digest("sha256:11cd0eb38bc3ceb958ffb2f9bd70be3fb317ce7d255c8a4c3f4af30e298aa1aab")
	f.fakeDocker.Images["11cd0b38bc3c"] = typesimage.InspectResponse{ID: string(expected)}
	actual, _, err := f.b.getDigestFromBuildOutput(f.ctx, bytes.NewBuffer([]byte(input)))
	if err != nil {
		t.Fatal(err)
	}
	if actual != expected {
		t.Errorf("Expected %s, got %s", expected, actual)
	}
}

func TestDumpImageDeployRef(t *testing.T) {
	f := newFakeDockerBuildFixture(t)

	digest := digest.Digest("sha256:11cd0eb38bc3ceb958ffb2f9bd70be3fb317ce7d255c8a4c3f4af30e298aa1aab")
	f.fakeDocker.Images["example-image:dev"] = typesimage.InspectResponse{ID: string(digest)}
	ref, err := f.b.DumpImageDeployRef(f.ctx, "example-image:dev")
	require.NoError(t, err)
	assert.Equal(t, "docker.io/library/example-image:tilt-11cd0eb38bc3ceb9", ref.String())
}

func makeDockerBuildErrorOutput(s string) string {
	b := &bytes.Buffer{}
	err := json.NewEncoder(b).Encode(s)
	if err != nil {
		panic(err)
	}

	return fmt.Sprintf(`{"errorDetail":{"message":%s},"error":%s}`, b.String(), b.String())
}

func TestCleanUpBuildKitErrors(t *testing.T) {
	for _, tc := range []struct {
		buildKitError     string
		expectedTiltError string
	}{
		// actual error currently emitted by buildkit when a `RUN` fails
		{
			//nolint
			buildKitError:     "failed to solve with frontend dockerfile.v0: failed to build LLB: executor failed running [/bin/sh -c go install github.com/tilt-dev/servantes/vigoda]: runc did not terminate sucessfully",
			expectedTiltError: "executor failed running [/bin/sh -c go install github.com/tilt-dev/servantes/vigoda]",
		},
		//nolint
		// artificial error - in case docker for some reason doesn't have "executor failed running", don't trim "runc did not terminate sucessfully"
		{
			//nolint
			buildKitError:     "failed to solve with frontend dockerfile.v0: failed to build LLB: [/bin/sh -c go install github.com/tilt-dev/servantes/vigoda]: runc did not terminate sucessfully",
			expectedTiltError: "[/bin/sh -c go install github.com/tilt-dev/servantes/vigoda]: runc did not terminate sucessfully",
		},
		// actual error currently emitted by buildkit when an `ADD` file is missing
		{
			buildKitError:     `failed to solve with frontend dockerfile.v0: failed to build LLB: failed to compute cache key: "/foo.txt" not found: not found`,
			expectedTiltError: `"/foo.txt" not found`,
		},
		// artificial error - in case docker fails to emit the double "not found", don't trim the one at the end
		// output in this case could do without the "failed to compute cache key", but this test is just ensuring we
		// err on the side of caution, rather than that we're emitting an optimal message for an artificial error
		{
			buildKitError:     `failed to solve with frontend dockerfile.v0: failed to build LLB: failed to compute cache key: "/foo.txt": not found`,
			expectedTiltError: `failed to compute cache key: "/foo.txt": not found`,
		},
		// artificial error - in case docker doesn't say "not found" at all
		{
			buildKitError:     `failed to solve with frontend dockerfile.v0: failed to build LLB: failed to compute cache key: "/foo.txt"`,
			expectedTiltError: `failed to compute cache key: "/foo.txt"`,
		},
		// actual error - trying to ADD a file from a directory that doesn't exist locally
		{
			buildKitError:     `failed to compute cache key: failed to walk /var/lib/docker/tmp/buildkit-mount818620576/base/src: lstat /var/lib/docker/tmp/buildkit-mount818620576/base/src: no such file or directory`,
			expectedTiltError: `base/src: no such file or directory`,
		},
		// check an unanticipated error that still has the annoying preamble
		{
			buildKitError:     "failed to solve with frontend dockerfile.v0: failed to build LLB: who knows, some made up explosion",
			expectedTiltError: "who knows, some made up explosion",
		},
		{
			// Error message when using
			// # syntax=docker/dockerfile:experimental
			//nolint
			buildKitError:     "failed to solve with frontend dockerfile.v0: failed to solve with frontend gateway.v0: rpc error: code = Unknown desc = failed to build LLB: executor failed running [/bin/sh -c pip install python-dateutil]: runc did not terminate sucessfully",
			expectedTiltError: "executor failed running [/bin/sh -c pip install python-dateutil]",
		},
	} {
		t.Run(tc.expectedTiltError, func(t *testing.T) {
			f := newFakeDockerBuildFixture(t)

			ctx, _, _ := testutils.CtxAndAnalyticsForTest()
			s := makeDockerBuildErrorOutput(tc.buildKitError)
			_, _, err := f.b.getDigestFromBuildOutput(ctx, strings.NewReader(s))
			require.NotNil(t, err)
			require.Equal(t, fmt.Sprintf("ImageBuild: %s", tc.expectedTiltError), err.Error())
		})
	}
}
