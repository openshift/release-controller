package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	releasecontroller "github.com/openshift/release-controller/pkg/release-controller"
	"github.com/openshift/release-controller/pkg/releasequalifiers"
	"gopkg.in/yaml.v2"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

func TestValidateReleaseConfigsVerifyByMinor(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		minor   string
		jobs    string
		wantErr string
	}{
		{name: "valid overlay", jobs: `"e2e": {"prowJob":{"name":"minor-e2e"}, "upgrade":true, "upgradeFrom":"PreviousMinor"}`},
		{name: "non-Stable mode", mode: "Layered", wantErr: "only supported for Stable releases"},
		{name: "patch key", minor: "7.10.0", wantErr: "canonical major.minor version"},
		{name: "leading zero in key", minor: "7.010", wantErr: "canonical major.minor version"},
		{name: "version range key", minor: ">=7.10", wantErr: "canonical major.minor version"},
		{name: "empty job name", jobs: `"": {}`, wantErr: "verify config has no name"},
		{name: "empty Prow job name", jobs: `"e2e": {"prowJob":{}}`, wantErr: "prow job for e2e has no name"},
		{name: "invalid environment variable", jobs: `"e2e": {"layeredImageEnvVar":"INVALID ENV"}`, wantErr: "invalid layeredImageEnvVar"},
		{name: "invalid upgrade source", jobs: `"e2e": {"upgradeFrom":"PreviousMajor"}`, wantErr: "invalid upgradeFrom"},
		{name: "unknown field", jobs: `"e2e": {"unexpected":true}`, wantErr: `unknown field "unexpected"`},
		{name: "blocking async", jobs: `"e2e": {"async":true}`, wantErr: "has async set but is not optional"},
		{name: "async with retries", jobs: `"e2e": {"async":true, "optional":true, "maxRetries":1}`, wantErr: "has async set with maxRetries > 0"},
		{name: "conflicting upgrade sources", jobs: `"e2e": {"upgradeFrom":"PreviousMinor", "upgradeFromRelease":{}}`, wantErr: "cannot have both upgradeFrom and upgradeFromRelease set"},
		{name: "approval qualifier", jobs: `"e2e": {"qualifiers":{"test":{"approval":true}}}`, wantErr: "must not specify approval"},
		{name: "optional aggregate", jobs: `"e2e": {"optional":true, "aggregatedProwJob":{}}`, wantErr: "cannot be both optional and an aggregatedProwJob"},
		{name: "job name conflicts with retry suffix", jobs: `"e2e-1": {}`, wantErr: "must not end with a dash followed by a number"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode, minor := tc.mode, tc.minor
			if mode == "" {
				mode = "Stable"
			}
			if minor == "" {
				minor = "7.10"
			}
			raw := fmt.Sprintf(`{"name":"test", "as":%q, "verify":{"e2e":{"prowJob":{"name":"shared-e2e"}}}, "verifyByMinor":{%q:{%s}}}`, mode, minor, tc.jobs)
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "release.json"), []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			err := validateReleaseConfigs(dir)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateReleaseConfigs() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyPeriodicFields(t *testing.T) {
	testCases := []struct {
		name        string
		input       releasecontroller.ReleaseConfig
		expectedErr bool
	}{{
		name: "Valid Cron",
		input: releasecontroller.ReleaseConfig{
			Name: "TestRelease",
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"aws": {
					Cron:    "0 8,20 * * *",
					ProwJob: &releasecontroller.ProwJobVerification{Name: "openshift-e2e-aws"},
				},
			},
		},
		expectedErr: false,
	}, {
		name: "Valid Interval",
		input: releasecontroller.ReleaseConfig{
			Name: "TestRelease",
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"aws": {
					Interval: "6h",
					ProwJob:  &releasecontroller.ProwJobVerification{Name: "openshift-e2e-aws"},
				},
			},
		},
		expectedErr: false,
	}, {
		name: "Missing Fields",
		input: releasecontroller.ReleaseConfig{
			Name: "TestRelease",
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"aws": {
					ProwJob: &releasecontroller.ProwJobVerification{Name: "openshift-e2e-aws"},
				},
			},
		},
		expectedErr: true,
	}, {
		name: "Interval and Cron",
		input: releasecontroller.ReleaseConfig{
			Name: "TestRelease",
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"aws": {
					Cron:     "0 8,20 * * *",
					Interval: "6h",
					ProwJob:  &releasecontroller.ProwJobVerification{Name: "openshift-e2e-aws"},
				},
			},
		},
		expectedErr: true,
	}, {
		name: "Invalid Cron",
		input: releasecontroller.ReleaseConfig{
			Name: "TestRelease",
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"aws": {
					Cron:    "0 8,25 * * *",
					ProwJob: &releasecontroller.ProwJobVerification{Name: "openshift-e2e-aws"},
				},
			},
		},
		expectedErr: true,
	}, {
		name: "Invalid Interval",
		input: releasecontroller.ReleaseConfig{
			Name: "TestRelease",
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"aws": {
					Interval: "6g",
					ProwJob:  &releasecontroller.ProwJobVerification{Name: "openshift-e2e-aws"},
				},
			},
		},
		expectedErr: true,
	}}
	for _, testCase := range testCases {
		errors := verifyPeriodicFields([]releasecontroller.ReleaseConfig{testCase.input})
		if testCase.expectedErr && len(errors) == 0 {
			t.Errorf("%s: Expected error but none given", testCase.name)
		}
		if !testCase.expectedErr && len(errors) > 0 {
			t.Errorf("%s: Did not expect error, received errors: %v", testCase.name, utilerrors.NewAggregate(errors))
		}
	}
}

func TestFindDuplicatePeriodics(t *testing.T) {
	goodConfigs := []releasecontroller.ReleaseConfig{{
		Name: "4.5.0-0.nightly",
		Periodic: map[string]releasecontroller.ReleasePeriodic{
			"upgrade": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-nightly",
				},
			},
			"upgrade-minor": {
				Upgrade:     true,
				UpgradeFrom: "PreviousMinor",
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.4-stable-to-4.5-nightly",
				},
			},
		},
	}, {
		Name: "4.6.0-0.nightly",
		Periodic: map[string]releasecontroller.ReleasePeriodic{
			"upgrade": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.6-nightly",
				},
			},
			"upgrade-minor": {
				Upgrade:     true,
				UpgradeFrom: "PreviousMinor",
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
				},
			},
		},
	}}
	sameConfigDuplicate := []releasecontroller.ReleaseConfig{{
		Name: "4.5.0-0.nightly",
		Periodic: map[string]releasecontroller.ReleasePeriodic{
			"upgrade": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-nightly",
				},
			},
			"upgrade2": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-nightly",
				},
			},
			"upgrade-minor": {
				Upgrade:     true,
				UpgradeFrom: "PreviousMinor",
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.4-stable-to-4.5-nightly",
				},
			},
		},
	}, {
		Name: "4.6.0-0.nightly",
		Periodic: map[string]releasecontroller.ReleasePeriodic{
			"upgrade": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.6-nightly",
				},
			},
			"upgrade-minor": {
				Upgrade:     true,
				UpgradeFrom: "PreviousMinor",
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
				},
			},
		},
	}}
	differentConfigDuplicate := []releasecontroller.ReleaseConfig{{
		Name: "4.5.0-0.nightly",
		Periodic: map[string]releasecontroller.ReleasePeriodic{
			"upgrade": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-nightly",
				},
			},
			"upgrade-minor": {
				Upgrade:     true,
				UpgradeFrom: "PreviousMinor",
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.4-stable-to-4.5-nightly",
				},
			},
		},
	}, {
		Name: "4.6.0-0.nightly",
		Periodic: map[string]releasecontroller.ReleasePeriodic{
			"upgrade": {
				Upgrade: true,
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-nightly",
				},
			},
			"upgrade-minor": {
				Upgrade:     true,
				UpgradeFrom: "PreviousMinor",
				ProwJob: &releasecontroller.ProwJobVerification{
					Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
				},
			},
		},
	}}

	testCases := []struct {
		name          string
		configs       []releasecontroller.ReleaseConfig
		errorExpected bool
	}{{
		name:          "Valid configs",
		configs:       goodConfigs,
		errorExpected: false,
	}, {
		name:          "Duplicate in one config",
		configs:       sameConfigDuplicate,
		errorExpected: true,
	}, {
		name:          "Duplicate in different configs",
		configs:       differentConfigDuplicate,
		errorExpected: true,
	}}

	for _, testCase := range testCases {
		errs := findDuplicatePeriodics(testCase.configs)
		if len(errs) == 0 && testCase.errorExpected {
			t.Errorf("%s: Expected error but received no errors", testCase.name)
		} else if len(errs) > 0 && !testCase.errorExpected {
			t.Errorf("%s: Expected no error, but got errors: %v", testCase.name, errs)
		}
	}
}

func TestValidateAsyncJobs(t *testing.T) {
	testCases := []struct {
		name        string
		configs     []releasecontroller.ReleaseConfig
		expectedErr bool
	}{
		{
			name: "async with optional is valid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"my-async-job": {
						Optional: true,
						Async:    true,
						ProwJob:  &releasecontroller.ProwJobVerification{Name: "some-job"},
					},
				},
			}},
			expectedErr: false,
		},
		{
			name: "async without optional is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"my-async-job": {
						Optional: false,
						Async:    true,
						ProwJob:  &releasecontroller.ProwJobVerification{Name: "some-job"},
					},
				},
			}},
			expectedErr: true,
		},
		{
			name: "async with maxRetries is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"my-async-job": {
						Optional:   true,
						Async:      true,
						MaxRetries: 3,
						ProwJob:    &releasecontroller.ProwJobVerification{Name: "some-job"},
					},
				},
			}},
			expectedErr: true,
		},
	}
	for _, testCase := range testCases {
		errs := validateAsyncJobs(testCase.configs)
		if len(errs) > 0 && !testCase.expectedErr {
			t.Errorf("%s: got error when error was not expected: %v", testCase.name, errs)
		}
		if len(errs) == 0 && testCase.expectedErr {
			t.Errorf("%s: did not get error when error was expected", testCase.name)
		}
	}
}

func TestValidateUpgradeJobs(t *testing.T) {
	testCases := []struct {
		name        string
		configs     []releasecontroller.ReleaseConfig
		expectedErr bool
	}{{
		name: "Good config",
		configs: []releasecontroller.ReleaseConfig{{
			Name: "4.6.0-0.nightly",
			Verify: map[string]releasecontroller.ReleaseVerification{
				"upgrade-minor": {
					Upgrade:     true,
					UpgradeFrom: "PreviousMinor",
					ProwJob: &releasecontroller.ProwJobVerification{
						Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
					},
				},
			},
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"upgrade-minor": {
					Upgrade: true,
					UpgradeFromRelease: &releasecontroller.UpgradeRelease{
						Prerelease: &releasecontroller.UpgradePrerelease{
							VersionBounds: releasecontroller.UpgradeVersionBounds{
								Lower: "4.5.0",
								Upper: "4.6.0-0",
							},
						},
					},
					ProwJob: &releasecontroller.ProwJobVerification{
						Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
					},
				},
			}},
		},
		expectedErr: false,
	}, {
		name: "Bad Verification",
		configs: []releasecontroller.ReleaseConfig{{
			Name: "4.6.0-0.nightly",
			Verify: map[string]releasecontroller.ReleaseVerification{
				"upgrade-minor": {
					Upgrade:     true,
					UpgradeFrom: "PreviousMinor",
					UpgradeFromRelease: &releasecontroller.UpgradeRelease{
						Prerelease: &releasecontroller.UpgradePrerelease{
							VersionBounds: releasecontroller.UpgradeVersionBounds{
								Lower: "4.5.0",
								Upper: "4.6.0-0",
							},
						},
					},
					ProwJob: &releasecontroller.ProwJobVerification{
						Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
					},
				},
			},
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"upgrade-minor": {
					Upgrade: true,
					UpgradeFromRelease: &releasecontroller.UpgradeRelease{
						Prerelease: &releasecontroller.UpgradePrerelease{
							VersionBounds: releasecontroller.UpgradeVersionBounds{
								Lower: "4.5.0",
								Upper: "4.6.0-0",
							},
						},
					},
					ProwJob: &releasecontroller.ProwJobVerification{
						Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
					},
				},
			},
		}},
		expectedErr: true,
	}, {
		name: "Bad Periodic",
		configs: []releasecontroller.ReleaseConfig{{
			Name: "4.6.0-0.nightly",
			Verify: map[string]releasecontroller.ReleaseVerification{
				"upgrade-minor": {
					Upgrade:     true,
					UpgradeFrom: "PreviousMinor",
					ProwJob: &releasecontroller.ProwJobVerification{
						Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
					},
				},
			},
			Periodic: map[string]releasecontroller.ReleasePeriodic{
				"upgrade-minor": {
					Upgrade:     true,
					UpgradeFrom: "PreviousMinor",
					UpgradeFromRelease: &releasecontroller.UpgradeRelease{
						Prerelease: &releasecontroller.UpgradePrerelease{
							VersionBounds: releasecontroller.UpgradeVersionBounds{
								Lower: "4.5.0",
								Upper: "4.6.0-0",
							},
						},
					},
					ProwJob: &releasecontroller.ProwJobVerification{
						Name: "release-openshift-origin-installer-e2e-aws-upgrade-4.5-stable-to-4.6-nightly",
					},
				},
			},
		}},
		expectedErr: true,
	}}
	for _, testCase := range testCases {
		errs := validateUpgradeJobs(testCase.configs)
		if len(errs) > 0 && !testCase.expectedErr {
			t.Errorf("%s: got error when error was not expected: %v", testCase.name, errs)
		}
		if len(errs) == 0 && testCase.expectedErr {
			t.Errorf("%s: did not get error when error was expected", testCase.name)
		}
	}
}

func TestValidateOptionalAggregatedJobs(t *testing.T) {
	testCases := []struct {
		name        string
		configs     []releasecontroller.ReleaseConfig
		expectedErr bool
	}{
		{
			name: "optional with aggregatedProwJob is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"analysis-job": {
						Optional: true,
						AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
							AnalysisJobCount: 10,
						},
					},
				},
			}},
			expectedErr: true,
		},
		{
			name: "non-optional with aggregatedProwJob is valid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"analysis-job": {
						Optional: false,
						AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
							AnalysisJobCount: 10,
						},
					},
				},
			}},
			expectedErr: false,
		},
		{
			name: "optional without aggregatedProwJob is valid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"my-optional-job": {
						Optional: true,
						ProwJob:  &releasecontroller.ProwJobVerification{Name: "some-job"},
					},
				},
			}},
			expectedErr: false,
		},
		{
			name: "non-optional without aggregatedProwJob is valid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"my-blocking-job": {
						Optional: false,
						ProwJob:  &releasecontroller.ProwJobVerification{Name: "some-job"},
					},
				},
			}},
			expectedErr: false,
		},
		{
			name: "multiple jobs with one invalid combination",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"good-job": {
						Optional: false,
						AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
							AnalysisJobCount: 10,
						},
					},
					"bad-job": {
						Optional: true,
						AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
							AnalysisJobCount: 5,
						},
					},
				},
			}},
			expectedErr: true,
		},
		{
			name: "invalid combination across multiple configs",
			configs: []releasecontroller.ReleaseConfig{
				{
					Name: "4.18.0-0.nightly",
					Verify: map[string]releasecontroller.ReleaseVerification{
						"good-job": {
							Optional: false,
							AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
								AnalysisJobCount: 10,
							},
						},
					},
				},
				{
					Name: "4.19.0-0.nightly",
					Verify: map[string]releasecontroller.ReleaseVerification{
						"bad-job": {
							Optional: true,
							AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
								AnalysisJobCount: 5,
							},
						},
					},
				},
			},
			expectedErr: true,
		},
		{
			name: "optional with aggregatedProwJob containing custom prowJob is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"analysis-job": {
						Optional: true,
						AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
							ProwJob: &releasecontroller.ProwJobVerification{
								Name: "custom-aggregator",
							},
							AnalysisJobCount: 10,
						},
					},
				},
			}},
			expectedErr: true,
		},
		{
			name: "all valid jobs across multiple configs",
			configs: []releasecontroller.ReleaseConfig{
				{
					Name: "4.18.0-0.nightly",
					Verify: map[string]releasecontroller.ReleaseVerification{
						"blocking-aggregated": {
							Optional: false,
							AggregatedProwJob: &releasecontroller.AggregatedProwJobVerification{
								AnalysisJobCount: 10,
							},
						},
						"optional-regular": {
							Optional: true,
							ProwJob:  &releasecontroller.ProwJobVerification{Name: "some-job"},
						},
					},
				},
				{
					Name: "4.19.0-0.nightly",
					Verify: map[string]releasecontroller.ReleaseVerification{
						"blocking-regular": {
							Optional: false,
							ProwJob:  &releasecontroller.ProwJobVerification{Name: "another-job"},
						},
					},
				},
			},
			expectedErr: false,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			errs := validateOptionalAggregatedJobs(testCase.configs)
			if len(errs) > 0 && !testCase.expectedErr {
				t.Errorf("got error when error was not expected: %v", errs)
			}
			if len(errs) == 0 && testCase.expectedErr {
				t.Errorf("did not get error when error was expected")
			}
		})
	}
}

func TestValidateQualifiersConfiguration(t *testing.T) {
	testCases := []struct {
		name        string
		configs     []releasecontroller.ReleaseConfig
		expectedErr bool
	}{
		{
			name: "Good config with no qualifiers",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"osd-aws": {
						Optional:   true,
						MaxRetries: 2,
						ProwJob: &releasecontroller.ProwJobVerification{
							Name: "periodic-ci-openshift-release-master-nightly-4.19-osd-aws",
						},
					},
				},
			},
			},
			expectedErr: false,
		},
		{
			name: "Good config with empty qualifier",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"osd-aws": {
						Optional:   true,
						MaxRetries: 2,
						ProwJob: &releasecontroller.ProwJobVerification{
							Name: "periodic-ci-openshift-release-master-nightly-4.19-osd-aws",
						},
						Qualifiers: releasequalifiers.ReleaseQualifiers{
							"test": {},
						},
					},
				},
			},
			},
			expectedErr: false,
		},
		{
			name: "Good config with simple overrides",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"osd-aws": {
						Optional:   true,
						MaxRetries: 2,
						ProwJob: &releasecontroller.ProwJobVerification{
							Name: "periodic-ci-openshift-release-master-nightly-4.19-osd-aws",
						},
						Qualifiers: releasequalifiers.ReleaseQualifiers{
							"test": {
								Enabled:            new(false),
								BadgeName:          "TEST",
								Description:        "An updated description when displaying badge details",
								PayloadBadgeStatus: releasequalifiers.BadgeStatusNo,
							},
						},
					},
				},
			}},
			expectedErr: false,
		},
		{
			name: "Approval=true in release config is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"osd-aws": {
						Optional: true,
						ProwJob: &releasecontroller.ProwJobVerification{
							Name: "periodic-ci-openshift-release-master-nightly-4.19-osd-aws",
						},
						Qualifiers: releasequalifiers.ReleaseQualifiers{
							"sdn-migration": {
								Approval:  new(true),
								Enabled:   new(true),
								BadgeName: "SDN Migration",
							},
						},
					},
				},
			}},
			expectedErr: true,
		},
		{
			name: "Approval=false in release config is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"osd-aws": {
						Optional: true,
						ProwJob: &releasecontroller.ProwJobVerification{
							Name: "periodic-ci-openshift-release-master-nightly-4.19-osd-aws",
						},
						Qualifiers: releasequalifiers.ReleaseQualifiers{
							"sdn-migration": {
								Approval:  new(false),
								BadgeName: "SDN Migration",
							},
						},
					},
				},
			}},
			expectedErr: true,
		},
	}
	for _, testCase := range testCases {
		errs := validateQualifiers(testCase.configs)
		if len(errs) > 0 && !testCase.expectedErr {
			t.Errorf("%s: got error when error was not expected: %v", testCase.name, errs)
		}
		if len(errs) == 0 && testCase.expectedErr {
			t.Errorf("%s: did not get error when error was expected", testCase.name)
		}
	}
}

func TestFindDuplicateQualifierIDs(t *testing.T) {
	testCases := []struct {
		name        string
		qualifiers  yaml.MapSlice
		expectedErr bool
	}{
		{
			name:        "no qualifiers",
			qualifiers:  yaml.MapSlice{},
			expectedErr: false,
		},
		{
			name: "unique qualifier IDs",
			qualifiers: yaml.MapSlice{
				{Key: "fips", Value: nil},
				{Key: "techpreview", Value: nil},
				{Key: "metal", Value: nil},
			},
			expectedErr: false,
		},
		{
			name: "duplicate qualifier IDs",
			qualifiers: yaml.MapSlice{
				{Key: "fips", Value: nil},
				{Key: "techpreview", Value: nil},
				{Key: "fips", Value: nil},
			},
			expectedErr: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			errs := findDuplicateQualifierIDs(testCase.qualifiers)
			if len(errs) > 0 && !testCase.expectedErr {
				t.Errorf("got error when error was not expected: %v", errs)
			}
			if len(errs) == 0 && testCase.expectedErr {
				t.Errorf("did not get error when error was expected")
			}
		})
	}
}

func TestValidateVerifyNames(t *testing.T) {
	testCases := []struct {
		name        string
		configs     []releasecontroller.ReleaseConfig
		expectedErr bool
	}{
		{
			name: "valid name",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"aws-e2e": {},
				},
			}},
			expectedErr: false,
		},
		{
			name: "name ending with dash and single digit is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"aws-e2e-1": {},
				},
			}},
			expectedErr: true,
		},
		{
			name: "name ending with dash and multiple digits is invalid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"aws-e2e-10": {},
				},
			}},
			expectedErr: true,
		},
		{
			name: "name with digits in the middle is valid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"aws-4x-e2e": {},
				},
			}},
			expectedErr: false,
		},
		{
			name: "name ending with digit but no dash is valid",
			configs: []releasecontroller.ReleaseConfig{{
				Name: "4.19.0-0.nightly",
				Verify: map[string]releasecontroller.ReleaseVerification{
					"e2e4": {},
				},
			}},
			expectedErr: false,
		},
		{
			name: "multiple configs with one invalid name",
			configs: []releasecontroller.ReleaseConfig{
				{
					Name: "4.18.0-0.nightly",
					Verify: map[string]releasecontroller.ReleaseVerification{
						"good-job": {},
					},
				},
				{
					Name: "4.19.0-0.nightly",
					Verify: map[string]releasecontroller.ReleaseVerification{
						"bad-job-3": {},
					},
				},
			},
			expectedErr: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			errs := validateVerifyNames(testCase.configs)
			if len(errs) > 0 && !testCase.expectedErr {
				t.Errorf("got error when error was not expected: %v", errs)
			}
			if len(errs) == 0 && testCase.expectedErr {
				t.Errorf("did not get error when error was expected")
			}
		})
	}
}

func TestValidateReleaseQualifiersConfig(t *testing.T) {
	testCases := []struct {
		name        string
		yamlContent string
		expectedErr bool
	}{
		{
			name: "valid config with unique qualifiers",
			yamlContent: `qualifiers:
  fips:
    enabled: true
    badgeName: FIPS
  techpreview:
    enabled: true
    badgeName: Tech Preview
`,
			expectedErr: false,
		},
		{
			name: "duplicate qualifier IDs",
			yamlContent: `qualifiers:
  fips:
    enabled: true
    badgeName: FIPS
  fips:
    enabled: false
    badgeName: FIPS2
`,
			expectedErr: true,
		},
		{
			name: "valid approval qualifier",
			yamlContent: `qualifiers:
  sdn-migration:
    approval: true
    enabled: true
    badgeName: SDN Migration
    summary: SDN Migration Approval
    description: Earned via team approval
    payloadBadgeStatus: OnSuccess
`,
			expectedErr: false,
		},
		{
			name: "invalid approval qualifier with failureLabels",
			yamlContent: `qualifiers:
  sdn-migration:
    approval: true
    enabled: true
    badgeName: SDN Migration
    labels:
      - some-label
`,
			expectedErr: true,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			tmpFile := t.TempDir() + "/qualifiers.yaml"
			if err := os.WriteFile(tmpFile, []byte(testCase.yamlContent), 0644); err != nil {
				t.Fatalf("failed to write temp file: %v", err)
			}
			errs := validateReleaseQualifiersConfig(tmpFile)
			hasErr := false
			for _, err := range errs {
				if err != nil {
					hasErr = true
					break
				}
			}
			if hasErr && !testCase.expectedErr {
				t.Errorf("got errors when none expected: %v", errs)
			}
			if !hasErr && testCase.expectedErr {
				t.Errorf("expected errors but got none")
			}
		})
	}
}
