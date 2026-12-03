package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	releasecontroller "github.com/openshift/release-controller/pkg/release-controller"
	"github.com/openshift/release-controller/pkg/releasequalifiers"
	"gopkg.in/robfig/cron.v2"
	"gopkg.in/yaml.v2"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
)

func validateConfigs(options *options) error {
	errors := []error{}
	errors = append(errors, validateReleaseConfigs(options.validateConfigs))
	if len(options.ReleaseQualifiersConfigPath) > 0 {
		errors = append(errors, validateReleaseQualifiersConfig(options.ReleaseQualifiersConfigPath)...)
	}
	return utilerrors.NewAggregate(errors)
}

func validateReleaseConfigs(configDir string) error {
	errors := []error{}
	releaseConfigs := []releasecontroller.ReleaseConfig{}
	err := filepath.Walk(configDir, func(path string, info os.FileInfo, err error) error {
		if info != nil && filepath.Ext(info.Name()) == ".json" {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			config := releasecontroller.ReleaseConfig{}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields() // Force errors on unknown fields
			if err := dec.Decode(&config); err != nil {
				errors = append(errors, fmt.Errorf("failed to unmarshal release configuration file %s: %v", info.Name(), err))
				return nil
			}
			releaseConfigs = append(releaseConfigs, config)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("error encountered while trying to read config files: %w", err)
	}
	// Validate each overlay independently so that job-name collisions with shared
	// jobs or other overlays cannot hide invalid definitions.
	verificationConfigs := releaseConfigs
	for _, config := range releaseConfigs {
		if err := releasecontroller.ValidateVerifyByMinor(&config); err != nil {
			errors = append(errors, fmt.Errorf("%s: %w", config.Name, err))
		}
		for minor, jobs := range config.VerifyByMinor {
			verificationConfigs = append(verificationConfigs, releasecontroller.ReleaseConfig{
				Name:   fmt.Sprintf("%s: verifyByMinor[%q]", config.Name, minor),
				Verify: jobs,
			})
		}
	}
	errors = append(errors, validateAsyncJobs(verificationConfigs)...)
	errors = append(errors, validateUpgradeJobs(verificationConfigs)...)
	errors = append(errors, verifyPeriodicFields(releaseConfigs)...)
	errors = append(errors, findDuplicatePeriodics(releaseConfigs)...)
	errors = append(errors, validateQualifiers(verificationConfigs)...)
	errors = append(errors, validateOptionalAggregatedJobs(verificationConfigs)...)
	errors = append(errors, validateVerifyNames(verificationConfigs)...)
	errors = append(errors, validateKonfluxReleases(releaseConfigs)...)
	return utilerrors.NewAggregate(errors)
}

// validateKonfluxReleases checks the konfluxRelease publish steps. These checks duplicate the
// ones ParseReleaseConfig makes, because this validator decodes the configs itself rather
// than going through ParseReleaseConfig, and a konfluxRelease step that only fails at runtime
// would silently never release.
func validateKonfluxReleases(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	errors := []error{}
	for _, config := range releaseConfigs {
		plans := map[string]string{}
		for stepName, publish := range config.Publish {
			if publish.KonfluxRelease == nil {
				continue
			}
			if err := releasecontroller.ValidateKonfluxReleasePublish(stepName, config.As, publish.KonfluxRelease); err != nil {
				errors = append(errors, fmt.Errorf("%s: %w", config.Name, err))
				continue
			}
			// Two steps releasing the same snapshot through the same release plan would
			// start the same pipeline twice.
			plan := fmt.Sprintf("%s/%s", publish.KonfluxRelease.Namespace, publish.KonfluxRelease.ReleasePlan)
			if previous, ok := plans[plan]; ok {
				errors = append(errors, fmt.Errorf("%s: konfluxRelease publish steps %s and %s both target release plan %s", config.Name, previous, stepName, plan))
				continue
			}
			plans[plan] = stepName
		}
	}
	return errors
}

func validateAsyncJobs(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	var errors []error
	for _, config := range releaseConfigs {
		for name, verify := range config.Verify {
			if verify.Async && !verify.Optional {
				errors = append(errors, fmt.Errorf("%s: verification job %s has async set but is not optional", config.Name, name))
			}
			if verify.Async && verify.MaxRetries > 0 {
				errors = append(errors, fmt.Errorf("%s: verification job %s has async set with maxRetries > 0, which is contradictory because async jobs are skipped by retry logic", config.Name, name))
			}
		}
	}
	return errors
}

func validateUpgradeJobs(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	errors := []error{}
	for _, config := range releaseConfigs {
		for name, verify := range config.Verify {
			if len(verify.UpgradeFrom) > 0 && verify.UpgradeFromRelease != nil {
				errors = append(errors, fmt.Errorf("%s: verification job %s cannot have both upgradeFrom and upgradeFromRelease set", config.Name, name))
			}
		}
		for name, periodic := range config.Periodic {
			if len(periodic.UpgradeFrom) > 0 && periodic.UpgradeFromRelease != nil {
				errors = append(errors, fmt.Errorf("%s: periodic job %s cannot have both upgradeFrom and upgradeFromRelease set", config.Name, name))
			}
		}
	}
	return errors
}

func verifyPeriodicFields(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	errors := []error{}
	for _, config := range releaseConfigs {
		for stepName, periodic := range config.Periodic {
			if periodic.Cron == "" && periodic.Interval == "" {
				errors = append(errors, fmt.Errorf("%s: periodic %s: must specify a cron or interval", config.Name, stepName))
			}
			if periodic.Cron != "" && periodic.Interval != "" {
				errors = append(errors, fmt.Errorf("%s: periodic %s: cannot have both cron and interval specified", config.Name, stepName))
			}
			if periodic.Interval != "" {
				if _, err := time.ParseDuration(periodic.Interval); err != nil {
					errors = append(errors, fmt.Errorf("%s: periodic %s: cannot parse interval: %w", config.Name, stepName, err))
				}
			}
			if periodic.Cron != "" {
				if _, err := cron.Parse(periodic.Cron); err != nil {
					errors = append(errors, fmt.Errorf("%s: periodic %s: cannot parse cron: %w", config.Name, stepName, err))
				}
			}
		}
	}
	return errors
}

func findDuplicatePeriodics(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	seen := make(map[string][]string)
	for _, config := range releaseConfigs {
		for stepName, periodic := range config.Periodic {
			steps, ok := seen[periodic.ProwJob.Name]
			if !ok {
				steps = []string{}
			}
			steps = append(steps, fmt.Sprintf("[%s: periodic: %s]", config.Name, stepName))
			seen[periodic.ProwJob.Name] = steps
		}
	}
	var duplicates []error
	for job, steps := range seen {
		if len(steps) == 1 {
			continue
		}
		duplicates = append(duplicates, fmt.Errorf("found job %s in multiple locations: %v", job, steps))
	}
	return duplicates
}

// validateQualifiers validates the contents of releasequalifiers.ReleaseQualifiers defined in releasecontroller.ReleaseConfig
func validateQualifiers(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	errors := []error{}
	for _, config := range releaseConfigs {
		for verificationName, verification := range config.Verify {
			for qualifierId, overrides := range verification.Qualifiers {
				if overrides.Approval != nil {
					errors = append(errors, fmt.Errorf("%s: qualifier %s must not specify approval in release config (approval qualifiers are only valid in global config)", verificationName, qualifierId))
					continue
				}
				if err := validateQualifier(qualifierId, overrides); err != nil {
					errors = append(errors, fmt.Errorf("unable to validate %q release qualifier %s: %v", verificationName, qualifierId, err))
				}
			}
		}
	}
	return errors
}

// rawConfigFile mirrors ConfigFile but uses yaml.MapSlice to preserve duplicate keys
type rawConfigFile struct {
	Qualifiers yaml.MapSlice `yaml:"qualifiers"`
}

// validateReleaseQualifiersConfig validates the contents of the file located at options.ReleaseQualifiersConfigPath
func validateReleaseQualifiersConfig(configPath string) []error {
	errors := []error{}
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return errors
	}

	// First pass: detect duplicate qualifier IDs using MapSlice (yaml.v2 maps silently deduplicate)
	rawConfig := rawConfigFile{}
	if err = yaml.Unmarshal(raw, &rawConfig); err == nil {
		errors = append(errors, findDuplicateQualifierIDs(rawConfig.Qualifiers)...)
	}

	// Second pass: typed decode + per-qualifier validation
	config := releasequalifiers.ConfigFile{}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.SetStrict(true)
	if err = dec.Decode(&config); err != nil {
		errors = append(errors, fmt.Errorf("failed to unmarshal release qualifier configuration file %s: %v", configPath, err))
		return errors
	}
	for qualifierId, overrides := range config.Qualifiers {
		errors = append(errors, validateQualifier(qualifierId, overrides))
	}
	return errors
}

// findDuplicateQualifierIDs checks a yaml.MapSlice for duplicate qualifier keys
func findDuplicateQualifierIDs(qualifiers yaml.MapSlice) []error {
	var errors []error
	seen := make(map[string]bool)
	for _, item := range qualifiers {
		key := fmt.Sprintf("%v", item.Key)
		if seen[key] {
			errors = append(errors, fmt.Errorf("duplicate qualifier ID %q", key))
		}
		seen[key] = true
	}
	return errors
}

func validateQualifier(name releasequalifiers.QualifierId, qualifier releasequalifiers.ReleaseQualifier) error {
	err := qualifier.Validate()
	if err != nil {
		return fmt.Errorf("unable to validate qualifier %s: %v", name, err)
	}
	return nil
}

func validateOptionalAggregatedJobs(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	var errors []error
	for _, config := range releaseConfigs {
		for name, verify := range config.Verify {
			if verify.Optional && verify.AggregatedProwJob != nil {
				errors = append(errors, fmt.Errorf("%s: verification job %q cannot be both optional and an aggregatedProwJob", config.Name, name))
			}
		}
	}
	return errors
}

var trailingDashDigitPattern = regexp.MustCompile(`-\d+$`)

func validateVerifyNames(releaseConfigs []releasecontroller.ReleaseConfig) []error {
	var errors []error
	for _, config := range releaseConfigs {
		for name := range config.Verify {
			if trailingDashDigitPattern.MatchString(name) {
				errors = append(errors, fmt.Errorf("%s: verification job %q must not end with a dash followed by a number", config.Name, name))
			}
		}
	}
	return errors
}
