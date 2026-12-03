package releasecontroller

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	lru "github.com/hashicorp/golang-lru"
	imagev1 "github.com/openshift/api/image/v1"
	imagelisters "github.com/openshift/client-go/image/listers/image/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

func TestGetVerificationJobsByMinor(t *testing.T) {
	const namespace = "test"
	const artSuffix = "-art"
	shared := map[string]ReleaseVerification{
		"smoke": {ProwJob: &ProwJobVerification{Name: "shared-smoke"}},
		"patch-upgrade": {
			Upgrade: true, UpgradeFrom: ReleaseUpgradeFromPreviousPatch,
			ProwJob: &ProwJobVerification{Name: "shared-patch"},
		},
	}
	major := ReleaseVerification{
		Upgrade: true,
		UpgradeFromRelease: &UpgradeRelease{Prerelease: &UpgradePrerelease{
			VersionBounds: UpgradeVersionBounds{Lower: "6.99.0", Upper: "7.0.0"},
		}},
		ProwJob: &ProwJobVerification{Name: "major-test"},
	}
	previousMinor := ReleaseVerification{
		Optional: true, Upgrade: true, UpgradeFrom: ReleaseUpgradeFromPreviousMinor,
		ProwJob: &ProwJobVerification{Name: "previous-minor-test"},
	}
	minorSmoke := ReleaseVerification{Optional: true, ProwJob: &ProwJobVerification{Name: "minor-smoke"}}
	config := ReleaseConfig{
		Name:   "test-stable",
		As:     ReleaseConfigModeStable,
		Verify: shared,
		VerifyByMinor: map[string]map[string]ReleaseVerification{
			"7.10": {"major-upgrade": major},
			"7.11": {"major-upgrade": major, "minor-upgrade": previousMinor, "smoke": minorSmoke},
			"7.12": {"minor-upgrade": previousMinor},
		},
	}

	parsedCache, err := lru.New(10)
	if err != nil {
		t.Fatal(err)
	}
	rawConfig, err := json.Marshal(map[string]any{
		"name": config.Name, "as": config.As, "verify": config.Verify, "verifyByMinor": config.VerifyByMinor,
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseReleaseConfig(string(rawConfig), parsedCache)
	if err != nil {
		t.Fatal(err)
	}

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := indexer.Add(&imagev1.ImageStream{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "integration"}}); err != nil {
		t.Fatal(err)
	}
	artSmoke := ReleaseVerification{ProwJob: &ProwJobVerification{Name: "art-smoke"}}
	artMajor := ReleaseVerification{Upgrade: true, ProwJob: &ProwJobVerification{Name: "art-major"}}
	for _, minor := range []string{"7.10", "7.11", "7.12", "7.13"} {
		jobs := map[string]ReleaseVerification{
			"art-smoke":     artSmoke,
			"art-optional":  {Optional: true, ProwJob: &ProwJobVerification{Name: "art-optional"}},
			"art-aggregate": {ProwJob: &ProwJobVerification{Name: "art-aggregate"}, AggregatedProwJob: &AggregatedProwJobVerification{}},
			"art-analysis":  {ProwJob: &ProwJobVerification{Name: "art-analysis"}, MultiJobAnalysis: true},
			"smoke":         {ProwJob: &ProwJobVerification{Name: "art-shared-collision"}},
		}
		if minor == "7.10" || minor == "7.11" {
			jobs["major-upgrade"] = artMajor
		}
		annotation, err := json.Marshal(map[string]any{"name": "test-art-" + minor, "to": "integration", "verify": jobs})
		if err != nil {
			t.Fatal(err)
		}
		stream := &imagev1.ImageStream{
			ObjectMeta: metav1.ObjectMeta{
				Name: minor + artSuffix, Namespace: namespace,
				Annotations: map[string]string{ReleaseAnnotationConfig: string(annotation)},
			},
			Status: imagev1.ImageStreamStatus{
				PublicDockerImageRepository: "registry.example.com/test/art",
				Tags:                        []imagev1.NamedTagEventList{{Tag: "latest"}},
			},
		}
		if err := indexer.Add(stream); err != nil {
			t.Fatal(err)
		}
	}
	lister := &MultiImageStreamLister{Listers: map[string]imagelisters.ImageStreamNamespaceLister{
		namespace: imagelisters.NewImageStreamLister(indexer).ImageStreams(namespace),
	}}
	artSmoke.Optional = true
	artMajor.Optional = true

	for _, tc := range []struct {
		name     string
		tag      string
		mode     string
		suffix   string
		omit     bool
		wantJobs map[string]ReleaseVerification
		wantErr  string
	}{
		{name: "first minor RC without ART", tag: "7.10.0-rc.1", wantJobs: map[string]ReleaseVerification{"major-upgrade": major}},
		{name: "first minor GA replaces inherited major", tag: "7.10.0", suffix: artSuffix, wantJobs: map[string]ReleaseVerification{"major-upgrade": major, "art-smoke": artSmoke}},
		{name: "next minor patch has both upgrade jobs", tag: "7.11.4", suffix: artSuffix, wantJobs: map[string]ReleaseVerification{"major-upgrade": major, "minor-upgrade": previousMinor, "smoke": minorSmoke, "art-smoke": artSmoke}},
		{name: "next minor replaces shared job without ART", tag: "7.11.6", wantJobs: map[string]ReleaseVerification{"major-upgrade": major, "minor-upgrade": previousMinor, "smoke": minorSmoke}},
		{name: "subsequent minor has only the minor overlay", tag: "7.12.0-rc.2", suffix: artSuffix, wantJobs: map[string]ReleaseVerification{"minor-upgrade": previousMinor, "art-smoke": artSmoke}},
		{name: "unmatched minor still inherits ART jobs", tag: "7.13.0", suffix: artSuffix, wantJobs: map[string]ReleaseVerification{"art-smoke": artSmoke}},
		{name: "same minor in a different major", tag: "8.10.0"},
		{name: "partial version", tag: "7.10", suffix: artSuffix, wantJobs: map[string]ReleaseVerification{"major-upgrade": artMajor, "art-smoke": artSmoke}},
		{name: "invalid tag", tag: "7.10.invalid"},
		{name: "integration stream", tag: "7.10.0", mode: "Integration", suffix: artSuffix},
		{name: "layered stream", tag: "7.10.0", mode: ReleaseConfigModeLayered, suffix: artSuffix},
		{name: "omitted overlay with ART", tag: "7.10.0-rc.1", suffix: artSuffix, omit: true, wantJobs: map[string]ReleaseVerification{"major-upgrade": artMajor, "art-smoke": artSmoke}},
		{name: "omitted overlay without ART", tag: "7.10.0-rc.1", omit: true},
		{name: "invalid tag still errors with ART", tag: "7.10.invalid", suffix: artSuffix, wantErr: "failed to get full stable verification jobs"},
		{name: "matching overlay still requires configured ART stream", tag: "7.10.0", suffix: "-missing", wantErr: "failed to get imagestream test/7.10-missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			releaseConfig := *parsed
			if tc.mode != "" {
				releaseConfig.As = tc.mode
			}
			if tc.omit {
				releaseConfig.VerifyByMinor = nil
			}
			release := &Release{Config: &releaseConfig, Target: &imagev1.ImageStream{ObjectMeta: metav1.ObjectMeta{Namespace: namespace}}}
			got, err := GetVerificationJobs(parsedCache, nil, lister, release, &imagev1.TagReference{Name: tc.tag}, tc.suffix)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || got != nil {
					t.Fatalf("GetVerificationJobs() = %v, %v, want no jobs and error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := maps.Clone(shared)
			maps.Copy(want, tc.wantJobs)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("verification jobs differ (-want +got):\n%s", diff)
			}
		})
	}

	cached, err := ParseReleaseConfig(string(rawConfig), parsedCache)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(config, *cached); diff != "" {
		t.Errorf("cached config changed (-want +got):\n%s", diff)
	}

	jobs, err := GetVerificationJobs(nil, nil, nil, &Release{Config: &ReleaseConfig{
		As: ReleaseConfigModeStable, VerifyByMinor: config.VerifyByMinor,
	}}, nil, "")
	if jobs != nil || err != nil {
		t.Errorf("GetVerificationJobs() with no shared jobs, tag or ART = %v, %v, want nil, nil", jobs, err)
	}
}

func TestSortedReleaseTags(t *testing.T) {
	tags := []imagev1.TagReference{
		{Name: "4.18.0", Annotations: map[string]string{
			ReleaseAnnotationSource: "test/releases", ReleaseAnnotationName: "test-release",
			ReleaseAnnotationCreationTimestamp: "2026-09-03T00:00:00Z",
		}},
		{Name: "4.19.0", Annotations: map[string]string{
			ReleaseAnnotationSource: "test/releases", ReleaseAnnotationName: "test-release",
			ReleaseAnnotationCreationTimestamp: "2026-09-02T00:00:00Z",
		}},
		{Name: "4.20.0", Annotations: map[string]string{
			ReleaseAnnotationSource: "test/releases", ReleaseAnnotationName: "test-release",
			ReleaseAnnotationCreationTimestamp: "2026-09-01T00:00:00Z",
		}},
	}
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{mode: ReleaseConfigModeStable, want: []string{"4.20.0", "4.19.0", "4.18.0"}},
		{mode: ReleaseConfigModeLayered, want: []string{"4.20.0", "4.19.0", "4.18.0"}},
		{mode: "Integration", want: []string{"4.18.0", "4.19.0", "4.20.0"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			release := &Release{
				Source: &imagev1.ImageStream{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "releases"}},
				Target: &imagev1.ImageStream{Spec: imagev1.ImageStreamSpec{Tags: tags}},
				Config: &ReleaseConfig{Name: "test-release", As: tc.mode},
			}
			var got []string
			for _, tag := range SortedReleaseTags(release) {
				got = append(got, tag.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("SortedReleaseTags() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsReferenceRelease(t *testing.T) {
	testCases := []struct {
		name     string
		release  *Release
		expected bool
	}{
		{
			name: "nil source returns false",
			release: &Release{
				Source: nil,
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{
						PullRepository: "quay.io/openshift-release-dev/ocp-release",
					},
				},
			},
			expected: false,
		},
		{
			name: "nil config returns false",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli", Reference: true},
						},
					},
				},
				Config: nil,
			},
			expected: false,
		},
		{
			name: "nil ReferenceRelease returns false",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli", Reference: true},
						},
					},
				},
				Config: &ReleaseConfig{
					Name: "4.17.0-0.nightly",
				},
			},
			expected: false,
		},
		{
			name: "non-reference tags returns false",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli"},
						},
					},
				},
				Config: &ReleaseConfig{
					Name: "4.17.0-0.nightly",
					ReferenceRelease: &ReferenceRelease{
						PullRepository: "quay.io/openshift-release-dev/ocp-release",
					},
				},
			},
			expected: false,
		},
		{
			name: "fully configured reference release returns true",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli", Reference: true},
						},
					},
				},
				Config: &ReleaseConfig{
					Name: "4.17.0-0.nightly",
					ReferenceRelease: &ReferenceRelease{
						PushRepository: "quay.io/openshift-release-dev/ocp-release",
						PullRepository: "quay.io/openshift-release-dev/ocp-release",
					},
				},
			},
			expected: true,
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := IsReferenceRelease(tc.release)
			if actual != tc.expected {
				t.Errorf("expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

func TestResolveCLIImage(t *testing.T) {
	testCases := []struct {
		name          string
		release       *Release
		mirror        *imagev1.ImageStream
		expected      string
		expectError   bool
		errorContains string
	}{
		{
			name: "override set returns override regardless of release type",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli", Reference: true},
						},
					},
				},
				Config: &ReleaseConfig{
					OverrideCLIImage: "quay.io/custom/cli:latest",
					ReferenceRelease: &ReferenceRelease{},
				},
			},
			mirror: &imagev1.ImageStream{
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{
						{Name: "cli", From: &corev1.ObjectReference{Kind: "DockerImage", Name: "registry.example.com/cli:v1"}},
					},
				},
			},
			expected: "quay.io/custom/cli:latest",
		},
		{
			name: "reference release with cli spec tag returns spec tag image",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli", Reference: true},
						},
					},
				},
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{},
				},
			},
			mirror: &imagev1.ImageStream{
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{
						{Name: "cli", From: &corev1.ObjectReference{Kind: "DockerImage", Name: "registry.example.com/cli:v1"}},
					},
				},
			},
			expected: "registry.example.com/cli:v1",
		},
		{
			name: "reference release with no cli spec tag returns error",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "other", Reference: true},
						},
					},
				},
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{},
				},
			},
			mirror: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ocp", Name: "4.17-art-latest"},
				Spec: imagev1.ImageStreamSpec{
					Tags: []imagev1.TagReference{
						{Name: "other"},
					},
				},
			},
			expectError:   true,
			errorContains: "4.17-art-latest",
		},
		{
			name: "traditional release with DockerImageRepository returns repo:cli",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli"},
						},
					},
				},
				Config: &ReleaseConfig{},
			},
			mirror: &imagev1.ImageStream{
				Status: imagev1.ImageStreamStatus{
					DockerImageRepository: "image-registry.openshift-image-registry.svc:5000/ocp/release",
				},
			},
			expected: "image-registry.openshift-image-registry.svc:5000/ocp/release:cli",
		},
		{
			name: "traditional release with empty DockerImageRepository returns error",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{
							{Name: "cli"},
						},
					},
				},
				Config: &ReleaseConfig{},
			},
			mirror: &imagev1.ImageStream{
				ObjectMeta: metav1.ObjectMeta{Namespace: "ocp", Name: "4.17-art-latest"},
				Status:     imagev1.ImageStreamStatus{},
			},
			expectError:   true,
			errorContains: "4.17-art-latest",
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			actual, err := ResolveCLIImage(tc.release, tc.mirror)
			if tc.expectError {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if tc.errorContains != "" && !strings.Contains(err.Error(), tc.errorContains) {
					t.Errorf("expected error to contain %q, got %q", tc.errorContains, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if actual != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, actual)
			}
		})
	}
}

func TestIsReferenceReleaseTag(t *testing.T) {
	testCases := []struct {
		name     string
		release  *Release
		tag      *imagev1.TagReference
		expected bool
	}{
		{
			name: "nil tag returns false",
			release: &Release{
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{PullRepository: "quay.io/openshift-release-dev/ocp-release"},
				},
			},
			tag:      nil,
			expected: false,
		},
		{
			name: "tag with Reference false returns false even in reference stream",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{{Name: "cli", Reference: true}},
					},
				},
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{PullRepository: "quay.io/openshift-release-dev/ocp-release"},
				},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: false},
			expected: false,
		},
		{
			name: "tag with Reference true but nil ReferenceRelease config returns false",
			release: &Release{
				Config: &ReleaseConfig{},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: true},
			expected: false,
		},
		{
			name: "tag with Reference true and valid ReferenceRelease returns true",
			release: &Release{
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{PullRepository: "quay.io/openshift-release-dev/ocp-release"},
				},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: true},
			expected: true,
		},
		{
			name: "nil Config returns false",
			release: &Release{
				Config: nil,
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: true},
			expected: false,
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := IsReferenceReleaseTag(tc.release, tc.tag)
			if actual != tc.expected {
				t.Errorf("expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

func TestChangelogImageReady(t *testing.T) {
	const tagName = "0.0.1-0.nightly-2025-01-01-000000"
	layeredTag := &imagev1.TagReference{
		Name: tagName,
		From: &corev1.ObjectReference{Kind: "DockerImage", Name: "quay.io/openshift/layered@sha256:1111"},
	}
	// A spec tag and the matching status tag, as the image stream reports them
	// once the import of generation 2 has completed.
	specTags := func(generation int64) []imagev1.TagReference {
		return []imagev1.TagReference{{Name: tagName, Generation: &generation, From: layeredTag.From}}
	}
	importedItems := []imagev1.TagEvent{{Image: "sha256:1111", Generation: 2, DockerImageReference: "quay.io/openshift/layered@sha256:1111"}}

	testCases := []struct {
		name     string
		release  *Release
		tag      *imagev1.TagReference
		expected bool
	}{
		{
			name:     "nil release is not ready",
			release:  nil,
			tag:      layeredTag,
			expected: false,
		},
		{
			name:     "nil tag is not ready",
			release:  &Release{Config: &ReleaseConfig{}, Target: &imagev1.ImageStream{}},
			tag:      nil,
			expected: false,
		},
		{
			name: "tag that the image stream has no status for is not ready",
			release: &Release{
				Config: &ReleaseConfig{},
				Target: &imagev1.ImageStream{Spec: imagev1.ImageStreamSpec{Tags: specTags(2)}},
			},
			tag:      layeredTag,
			expected: false,
		},
		{
			name: "tag that has not imported an image yet is not ready",
			release: &Release{
				Config: &ReleaseConfig{},
				Target: &imagev1.ImageStream{
					Spec:   imagev1.ImageStreamSpec{Tags: specTags(2)},
					Status: imagev1.ImageStreamStatus{Tags: []imagev1.NamedTagEventList{{Tag: tagName}}},
				},
			},
			tag:      layeredTag,
			expected: false,
		},
		{
			name: "tag whose import failed is not ready",
			release: &Release{
				Config: &ReleaseConfig{},
				Target: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{Tags: specTags(2)},
					Status: imagev1.ImageStreamStatus{Tags: []imagev1.NamedTagEventList{{
						Tag:        tagName,
						Items:      importedItems,
						Conditions: []imagev1.TagEventCondition{{Type: imagev1.ImportSuccess, Status: corev1.ConditionFalse}},
					}}},
				},
			},
			tag:      layeredTag,
			expected: false,
		},
		{
			name: "tag whose latest generation has not imported yet is not ready",
			release: &Release{
				Config: &ReleaseConfig{},
				Target: &imagev1.ImageStream{
					Spec:   imagev1.ImageStreamSpec{Tags: specTags(3)},
					Status: imagev1.ImageStreamStatus{Tags: []imagev1.NamedTagEventList{{Tag: tagName, Items: importedItems}}},
				},
			},
			tag:      layeredTag,
			expected: false,
		},
		{
			name: "fully imported tag is ready",
			release: &Release{
				Config: &ReleaseConfig{},
				Target: &imagev1.ImageStream{
					Spec:   imagev1.ImageStreamSpec{Tags: specTags(2)},
					Status: imagev1.ImageStreamStatus{Tags: []imagev1.NamedTagEventList{{Tag: tagName, Items: importedItems}}},
				},
			},
			tag:      layeredTag,
			expected: true,
		},
		{
			name: "reference release tag is ready without being imported",
			release: &Release{
				Config: &ReleaseConfig{
					ReferenceRelease: &ReferenceRelease{PullRepository: "quay.io/openshift-release-dev/ocp-release"},
				},
				Target: &imagev1.ImageStream{},
			},
			tag:      &imagev1.TagReference{Name: tagName, Reference: true},
			expected: true,
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := ChangelogImageReady(tc.release, tc.tag)
			if actual != tc.expected {
				t.Errorf("expected %t, got %t", tc.expected, actual)
			}
		})
	}
}

func TestLayeredReleaseImage(t *testing.T) {
	testCases := []struct {
		name     string
		tag      *imagev1.TagReference
		expected string
	}{
		{
			name:     "nil tag returns empty string",
			tag:      nil,
			expected: "",
		},
		{
			name:     "tag without a source returns empty string",
			tag:      &imagev1.TagReference{Name: "0.0.1-0.nightly-2025-01-01-000000"},
			expected: "",
		},
		{
			name: "tag sourced from an imagestream tag returns empty string",
			tag: &imagev1.TagReference{
				Name: "0.0.1-0.nightly-2025-01-01-000000",
				From: &corev1.ObjectReference{Kind: "ImageStreamTag", Name: "hypershift:latest"},
			},
			expected: "",
		},
		{
			name: "tag sourced from a docker image returns the image",
			tag: &imagev1.TagReference{
				Name:      "0.0.1-0.nightly-2025-01-01-000000",
				Reference: true,
				From:      &corev1.ObjectReference{Kind: "DockerImage", Name: "quay.io/redhat-user-workloads/tenant/hypershift-operator@sha256:9651b2b8c64bd9ac53b6318101f4a0c849ebc1641e9ab0be5f69eed70c3e0c63"},
			},
			expected: "quay.io/redhat-user-workloads/tenant/hypershift-operator@sha256:9651b2b8c64bd9ac53b6318101f4a0c849ebc1641e9ab0be5f69eed70c3e0c63",
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := LayeredReleaseImage(tc.tag)
			if actual != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, actual)
			}
		})
	}
}

func TestChangelogGeneration(t *testing.T) {
	testCases := []struct {
		name           string
		config         *ReleaseConfig
		expected       ChangelogGenerationMode
		expectedEnable bool
	}{
		{
			name:           "nil config generates changelogs from image references",
			config:         nil,
			expected:       ChangelogGenerationFromImageReferences,
			expectedEnable: true,
		},
		{
			name:           "integration release generates changelogs from image references",
			config:         &ReleaseConfig{Name: "4.21.0-0.nightly"},
			expected:       ChangelogGenerationFromImageReferences,
			expectedEnable: true,
		},
		{
			name:           "stable release generates changelogs from image references",
			config:         &ReleaseConfig{Name: "4-stable", As: ReleaseConfigModeStable},
			expected:       ChangelogGenerationFromImageReferences,
			expectedEnable: true,
		},
		{
			name:           "release that disables changelogs",
			config:         &ReleaseConfig{Name: "4-stable", As: ReleaseConfigModeStable, ChangelogGeneration: ChangelogGenerationDisabled},
			expected:       ChangelogGenerationDisabled,
			expectedEnable: false,
		},
		{
			name:           "layered release does not generate changelogs by default",
			config:         &ReleaseConfig{Name: "4.21.0-0.hypershift", As: ReleaseConfigModeLayered},
			expected:       ChangelogGenerationDisabled,
			expectedEnable: false,
		},
		{
			name:           "layered release generates changelogs when opted in",
			config:         &ReleaseConfig{Name: "4.21.0-0.hypershift", As: ReleaseConfigModeLayered, ChangelogGeneration: ChangelogGenerationFromImageReferences},
			expected:       ChangelogGenerationFromImageReferences,
			expectedEnable: true,
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if actual := ChangelogGeneration(tc.config); actual != tc.expected {
				t.Errorf("expected mode %q, got %q", tc.expected, actual)
			}
			if actual := ChangelogEnabled(tc.config); actual != tc.expectedEnable {
				t.Errorf("expected enabled %t, got %t", tc.expectedEnable, actual)
			}
		})
	}
}

func TestReleasePullSpec(t *testing.T) {
	testCases := []struct {
		name     string
		release  *Release
		tag      *imagev1.TagReference
		expected string
	}{
		{
			name: "nil tag returns empty string",
			release: &Release{
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "registry.ci.openshift.org/ocp/release",
					},
				},
				Config: &ReleaseConfig{Name: "4.17.0-0.nightly"},
			},
			tag:      nil,
			expected: "",
		},
		{
			name: "tag with Reference false uses Target pull spec",
			release: &Release{
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "registry.ci.openshift.org/ocp/release",
					},
				},
				Config: &ReleaseConfig{Name: "4.17.0-0.nightly"},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: false},
			expected: "registry.ci.openshift.org/ocp/release:4.17.0-0.nightly-2025-01-01-000000",
		},
		{
			name: "tag with Reference true and ReferenceRelease uses external repo",
			release: &Release{
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "registry.ci.openshift.org/ocp/release",
					},
				},
				Config: &ReleaseConfig{
					Name: "4.17.0-0.nightly",
					ReferenceRelease: &ReferenceRelease{
						PushRepository: "quay.io/openshift-release-dev/ocp-release",
						PullRepository: "quay.io/openshift-release-dev/ocp-release",
					},
				},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: true},
			expected: "quay.io/openshift-release-dev/ocp-release:rc_payload__4.17.0-0.nightly-2025-01-01-000000",
		},
		{
			name: "tag with Reference true but nil ReferenceRelease config falls back to Target",
			release: &Release{
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "registry.ci.openshift.org/ocp/release",
					},
				},
				Config: &ReleaseConfig{Name: "4.17.0-0.nightly"},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: true},
			expected: "registry.ci.openshift.org/ocp/release:4.17.0-0.nightly-2025-01-01-000000",
		},
		{
			name: "tag with Reference true and empty PullRepository returns empty string",
			release: &Release{
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "registry.ci.openshift.org/ocp/release",
					},
				},
				Config: &ReleaseConfig{
					Name: "4.17.0-0.nightly",
					ReferenceRelease: &ReferenceRelease{
						PushRepository: "quay.io/openshift-release-dev/ocp-release",
						PullRepository: "",
					},
				},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: true},
			expected: "",
		},
		{
			name: "tag with Reference false and empty PublicDockerImageRepository returns empty string",
			release: &Release{
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "",
					},
				},
				Config: &ReleaseConfig{Name: "4.17.0-0.nightly"},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: false},
			expected: "",
		},
		{
			name: "transitional: reference source but legacy tag (Reference false) resolves to local Target",
			release: &Release{
				Source: &imagev1.ImageStream{
					Spec: imagev1.ImageStreamSpec{
						Tags: []imagev1.TagReference{{Name: "cli", Reference: true}},
					},
				},
				Target: &imagev1.ImageStream{
					Status: imagev1.ImageStreamStatus{
						PublicDockerImageRepository: "registry.ci.openshift.org/ocp/release",
					},
				},
				Config: &ReleaseConfig{
					Name: "4.17.0-0.nightly",
					ReferenceRelease: &ReferenceRelease{
						PushRepository: "quay.io/openshift-release-dev/ocp-release",
						PullRepository: "quay.io/openshift-release-dev/ocp-release",
					},
				},
			},
			tag:      &imagev1.TagReference{Name: "4.17.0-0.nightly-2025-01-01-000000", Reference: false},
			expected: "registry.ci.openshift.org/ocp/release:4.17.0-0.nightly-2025-01-01-000000",
		},
	}

	t.Parallel()
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := ReleasePullSpec(tc.release, tc.tag)
			if actual != tc.expected {
				t.Errorf("expected %q, got %q", tc.expected, actual)
			}
		})
	}
}
