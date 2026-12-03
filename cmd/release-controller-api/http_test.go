package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/blang/semver"
	"github.com/gorilla/mux"
	imagev1 "github.com/openshift/api/image/v1"
	imagelisters "github.com/openshift/client-go/image/listers/image/v1"
	releasepayloadlister "github.com/openshift/release-controller/pkg/client/listers/release/v1alpha1"
	releasecontroller "github.com/openshift/release-controller/pkg/release-controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

func TestAPIReleaseConfigWithOnlyMinorVerification(t *testing.T) {
	const namespace = "test"
	const name = "test-stable"
	const raw = `{"name":"test-stable","as":"Stable","verifyByMinor":{"7.10":{"e2e":{"prowJob":{"name":"minor-e2e"}}}}}`
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	stream := &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name,
			Annotations: map[string]string{releasecontroller.ReleaseAnnotationConfig: raw},
		},
		Status: imagev1.ImageStreamStatus{
			PublicDockerImageRepository: "registry.example.com/test/stable",
			Tags:                        []imagev1.NamedTagEventList{{Tag: "7.10.0"}},
		},
	}
	if err := indexer.Add(stream); err != nil {
		t.Fatal(err)
	}
	controller := &Controller{
		releaseLister: &releasecontroller.MultiImageStreamLister{Listers: map[string]imagelisters.ImageStreamNamespaceLister{
			namespace: imagelisters.NewImageStreamLister(indexer).ImageStreams(namespace),
		}},
		releasePayloadLister: releasepayloadlister.NewReleasePayloadLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, nil)),
	}
	request := mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/api/v1/releasestream/test-stable/config", nil), map[string]string{"release": name})
	response := httptest.NewRecorder()
	controller.apiReleaseConfig(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("config status = %d, body = %s", response.Code, response.Body.String())
	}
	var config struct {
		VerifyByMinor map[string]map[string]releasecontroller.ReleaseVerification `json:"verifyByMinor"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &config); err != nil {
		t.Fatal(err)
	}
	job := config.VerifyByMinor["7.10"]["e2e"].ProwJob
	if job == nil || job.Name != "minor-e2e" {
		t.Errorf("expected overlay job in config response, got %s", response.Body.String())
	}
}

var reference4Stable = releasecontroller.StableRelease{
	Versions: []releasecontroller.SemanticVersion{{
		Version: &semver.Version{Major: 4, Minor: 13, Patch: 0, Pre: []semver.PRVersion{{VersionStr: "rc", IsNum: false}, {VersionNum: 0, IsNum: true}}},
	}, {
		Version: &semver.Version{Major: 4, Minor: 12, Patch: 2},
	}, {
		Version: &semver.Version{Major: 4, Minor: 12, Patch: 1},
	}, {
		Version: &semver.Version{Major: 4, Minor: 12, Patch: 0},
	}, {
		Version: &semver.Version{Major: 4, Minor: 11, Patch: 2},
	}, {
		Version: &semver.Version{Major: 4, Minor: 11, Patch: 1},
	}, {
		Version: &semver.Version{Major: 4, Minor: 11, Patch: 0},
	}},
}

var reference4Preview = releasecontroller.StableRelease{
	Versions: []releasecontroller.SemanticVersion{{
		Version: &semver.Version{Major: 4, Minor: 13, Patch: 0, Pre: []semver.PRVersion{{VersionStr: "ec", IsNum: false}, {VersionNum: 0, IsNum: true}}},
	}, {
		Version: &semver.Version{Major: 4, Minor: 12, Patch: 0, Pre: []semver.PRVersion{{VersionStr: "ec", IsNum: false}, {VersionNum: 2, IsNum: true}}},
	}, {
		Version: &semver.Version{Major: 4, Minor: 12, Patch: 0, Pre: []semver.PRVersion{{VersionStr: "ec", IsNum: false}, {VersionNum: 1, IsNum: true}}},
	}, {
		Version: &semver.Version{Major: 4, Minor: 12, Patch: 0, Pre: []semver.PRVersion{{VersionStr: "ec", IsNum: false}, {VersionNum: 0, IsNum: true}}},
	}},
}

func TestChangelogEnabled(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name     string
		tagInfo  releaseTagInfo
		expected bool
	}{{
		name:     "tag without release info",
		tagInfo:  releaseTagInfo{Tag: "4.13.0-rc.0"},
		expected: true,
	}, {
		name: "tag of a non layered stream",
		tagInfo: releaseTagInfo{
			Tag:  "4.13.0-rc.0",
			Info: &ReleaseStreamTag{Release: &releasecontroller.Release{Config: &releasecontroller.ReleaseConfig{Name: "4-stable", As: releasecontroller.ReleaseConfigModeStable}}},
		},
		expected: true,
	}, {
		name: "tag of a layered stream",
		tagInfo: releaseTagInfo{
			Tag:  "0.0.1-0.nightly-2025-01-01-000000",
			Info: &ReleaseStreamTag{Release: &releasecontroller.Release{Config: &releasecontroller.ReleaseConfig{Name: "hypershift", As: releasecontroller.ReleaseConfigModeLayered}}},
		},
		expected: false,
	}, {
		name: "tag of a layered stream that opted into changelogs",
		tagInfo: releaseTagInfo{
			Tag:  "0.0.1-0.nightly-2025-01-01-000000",
			Info: &ReleaseStreamTag{Release: &releasecontroller.Release{Config: &releasecontroller.ReleaseConfig{Name: "hypershift", As: releasecontroller.ReleaseConfigModeLayered, ChangelogGeneration: releasecontroller.ChangelogGenerationFromImageReferences}}},
		},
		expected: true,
	}}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if actual := tc.tagInfo.changelogEnabled(); actual != tc.expected {
				t.Errorf("Expected %t, got %t", tc.expected, actual)
			}
		})
	}
}

func TestNextMinor(t *testing.T) {
	t.Parallel()
	testCases := []struct {
		name        string
		tagInfo     releaseTagInfo
		expectedTag string
	}{{
		name: "References with ECs first",
		tagInfo: releaseTagInfo{
			Tag: "4.13.0-rc.0",
			Info: &ReleaseStreamTag{
				Stable: &releasecontroller.StableReferences{
					Releases: releasecontroller.StableReleases{reference4Preview, reference4Stable},
				},
			},
		},
		expectedTag: "4.12.2",
	}, {
		name: "References with stable first",
		tagInfo: releaseTagInfo{
			Tag: "4.13.0-rc.0",
			Info: &ReleaseStreamTag{
				Stable: &releasecontroller.StableReferences{
					Releases: releasecontroller.StableReleases{reference4Stable, reference4Preview},
				},
			},
		},
		expectedTag: "4.12.2",
	}, {
		name: "Previous for 4.12.3",
		tagInfo: releaseTagInfo{
			Tag: "4.12.3",
			Info: &ReleaseStreamTag{
				Stable: &releasecontroller.StableReferences{
					Releases: releasecontroller.StableReleases{reference4Preview, reference4Stable},
				},
			},
		},
		expectedTag: "4.11.2",
	}}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actualTag := previousMinor(&tc.tagInfo)
			if actualTag != tc.expectedTag {
				t.Errorf("Expected tag %s, got %s", tc.expectedTag, actualTag)
			}
		})
	}
}
