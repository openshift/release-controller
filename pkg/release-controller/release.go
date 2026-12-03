package releasecontroller

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver"
	lru "github.com/hashicorp/golang-lru"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog"

	"maps"

	imagev1 "github.com/openshift/api/image/v1"
	releasepayloadlisters "github.com/openshift/release-controller/pkg/client/listers/release/v1alpha1"
)

var (
	ErrStreamNotFound    = fmt.Errorf("no release configuration exists with the requested name")
	ErrStreamTagNotFound = fmt.Errorf("no tags exist within the release that satisfy the request")
)

// validEnvVarName matches the names that can safely be injected into a prow job
// as both an environment variable and a ci-operator multi stage parameter.
var validEnvVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// isValidEnvVarName reports whether name can be used as an environment variable
// name. An empty name is valid, callers treat it as unset.
func isValidEnvVarName(name string) bool {
	return len(name) == 0 || validEnvVarName.MatchString(name)
}

type StableReferences struct {
	Releases StableReleases
}

type StableReleases []StableRelease

func (v StableReleases) Less(i, j int) bool {
	return v[i].Version.Compare(v[j].Version) > 0
}

func (v StableReleases) Len() int      { return len(v) }
func (v StableReleases) Swap(i, j int) { v[i], v[j] = v[j], v[i] }

type StableRelease struct {
	Release  *Release
	Version  semver.Version
	Versions SemanticVersions
}

type dockerImageConfig struct {
	Architecture string `json:"architecture"`
	Os           string `json:"os"`
}

type imageInfoConfig struct {
	Config *dockerImageConfig `json:"config"`
	Digest string             `json:"digest"`
	Name   string             `json:"name"`
}

func (c imageInfoConfig) GenerateDigestPullSpec() string {
	if strings.Contains(c.Name, "@sha256:") {
		return fmt.Sprintf("%s@%s", strings.Split(c.Name, "@sha256:")[0], c.Digest)
	}
	return fmt.Sprintf("%s@%s", strings.Split(c.Name, ":")[0], c.Digest)
}

func (r *Release) HasInconsistencies() bool {
	for _, tag := range r.Source.Spec.Tags {
		if _, ok := tag.Annotations[ReleaseAnnotationInconsistency]; ok {
			return true
		}
	}
	if _, ok := r.Source.Annotations[ReleaseAnnotationInconsistency]; ok {
		return true
	}
	return false
}

func ReleaseDefinition(is *imagev1.ImageStream, releaseConfigCache *lru.Cache, eventRecorder record.EventRecorder, releaseLister MultiImageStreamLister) (*Release, bool, error) {
	src, ok := is.Annotations[ReleaseAnnotationConfig]
	if !ok {
		return nil, false, nil
	}

	cfg, err := ParseReleaseConfig(src, releaseConfigCache)
	if err != nil {
		err = fmt.Errorf("the %s annotation for %s is invalid: %v", ReleaseAnnotationConfig, is.Name, err)
		eventRecorder.Eventf(is, corev1.EventTypeWarning, "InvalidReleaseDefinition", "%v", err)
		return nil, false, TerminalError{err}
	}

	if is.Status.PublicDockerImageRepository == "" && (cfg.ReferenceRelease == nil || !HasReferenceSpecTags(is) || len(is.Spec.Tags) == 0) {
		klog.V(4).Infof("The release input has no public docker image repository, waiting")
		return nil, false, nil
	}

	if len(is.Status.Tags) == 0 {
		if len(is.Spec.Tags) > 0 && HasReferenceSpecTags(is) && cfg.ReferenceRelease != nil {
			klog.V(4).Infof("The release input has no status tags, but has reference true spec tags, assuming reference-based release")
		} else {
			klog.V(4).Infof("The release input has no status tags, waiting")
			return nil, false, nil
		}
	}

	switch cfg.As {
	case ReleaseConfigModeStable, ReleaseConfigModeLayered:
		r := &Release{
			Source: is,
			Target: is,
			Config: cfg,
		}
		return r, true, nil
	default:
		targetImageStream, err := releaseLister.ImageStreams(is.Namespace).Get(cfg.To)
		if errors.IsNotFound(err) {
			// TODO: something special here?
			klog.V(2).Infof("The release image stream %s/%s does not exist", is.Namespace, cfg.To)
			return nil, false, TerminalError{fmt.Errorf("the output release image stream %s/%s does not exist", is.Namespace, cfg.To)}
		}
		if err != nil {
			return nil, false, fmt.Errorf("unable to lookup release image stream: %v", err)
		}
		r := &Release{
			Source: is,
			Target: targetImageStream,
			Config: cfg,
		}
		return r, true, nil
	}
}

func ParseReleaseConfig(data string, configCache *lru.Cache) (*ReleaseConfig, error) {
	// TODO: bumping this from 16 to 24 to allow for current releases to continue processing.  We need to consider improvements in the space before bumping again.
	if len(data) > 24*1024 {
		return nil, fmt.Errorf("release config must be less than 24k")
	}
	if configCache != nil {
		obj, ok := configCache.Get(data)
		if ok {
			cfg := obj.(ReleaseConfig)
			return &cfg, nil
		}
	}
	cfg := &ReleaseConfig{}
	if err := json.Unmarshal([]byte(data), cfg); err != nil {
		return nil, err
	}
	if len(cfg.Name) == 0 {
		return nil, fmt.Errorf("release config must have a valid name")
	}
	if len(cfg.To) == 0 && cfg.As != ReleaseConfigModeStable && cfg.As != ReleaseConfigModeLayered {
		return nil, fmt.Errorf("release must specify 'to' unless 'as' is 'Stable' or 'Layered'")
	}
	if !isValidEnvVarName(cfg.LayeredImageEnvVar) {
		return nil, fmt.Errorf("release has an invalid layeredImageEnvVar: %s", cfg.LayeredImageEnvVar)
	}
	switch cfg.ChangelogGeneration {
	case ChangelogGenerationFromImageReferences, ChangelogGenerationDisabled, "":
	default:
		return nil, fmt.Errorf("release has an invalid changelogGeneration: %s", cfg.ChangelogGeneration)
	}
	if err := validateVerificationJobs(cfg.Verify); err != nil {
		return nil, err
	}
	if err := ValidateVerifyByMinor(cfg); err != nil {
		return nil, err
	}
	for name, periodic := range cfg.Periodic {
		if !isValidEnvVarName(periodic.LayeredImageEnvVar) {
			return nil, fmt.Errorf("periodic config %s has an invalid layeredImageEnvVar: %s", name, periodic.LayeredImageEnvVar)
		}
	}
	for name, publish := range cfg.Publish {
		if len(name) == 0 {
			return nil, fmt.Errorf("publish config has no name")
		}
		if publish.TagRef != nil {
			if len(publish.TagRef.Name) == 0 {
				return nil, fmt.Errorf("tagRef publish for %s has no name", name)
			}
		}
		if publish.ImageStreamRef != nil {
			if len(publish.ImageStreamRef.Name) == 0 {
				return nil, fmt.Errorf("imageStreamRef publish for %s has no name", name)
			}
		}
		if publish.ExternalRegistry != nil {
			if len(publish.ExternalRegistry.Registry) == 0 {
				return nil, fmt.Errorf("externalRegistry publish for %s has no registry", name)
			}
			if len(publish.ExternalRegistry.SecretName) == 0 {
				return nil, fmt.Errorf("externalRegistry publish for %s has no secretName", name)
			}
		}
		if publish.KonfluxRelease != nil {
			if err := ValidateKonfluxReleasePublish(name, cfg.As, publish.KonfluxRelease); err != nil {
				return nil, err
			}
		}
	}
	copied := *cfg
	if configCache != nil {
		configCache.Add(data, copied)
	}
	return cfg, nil
}

// ValidateVerifyByMinor checks that the overlay applies to a Stable stream and
// uses canonical major.minor keys and valid verification job definitions.
func ValidateVerifyByMinor(config *ReleaseConfig) error {
	if len(config.VerifyByMinor) > 0 && config.As != ReleaseConfigModeStable {
		return fmt.Errorf("verifyByMinor is only supported for Stable releases")
	}
	for minor, jobs := range config.VerifyByMinor {
		version, err := semver.Parse(minor + ".0")
		if err != nil || SemverToMajorMinor(version) != minor {
			return fmt.Errorf("verifyByMinor key %q must be a canonical major.minor version", minor)
		}
		if err := validateVerificationJobs(jobs); err != nil {
			return fmt.Errorf("verifyByMinor[%q]: %w", minor, err)
		}
	}
	return nil
}

func validateVerificationJobs(jobs map[string]ReleaseVerification) error {
	for name, verify := range jobs {
		if len(name) == 0 {
			return fmt.Errorf("verify config has no name")
		}
		if !isValidEnvVarName(verify.LayeredImageEnvVar) {
			return fmt.Errorf("verify config %s has an invalid layeredImageEnvVar: %s", name, verify.LayeredImageEnvVar)
		}
		switch verify.UpgradeFrom {
		case ReleaseUpgradeFromPreviousMinor, ReleaseUpgradeFromPreviousPatch, ReleaseUpgradeFromPrevious, "":
		default:
			return fmt.Errorf("verify config %s has an invalid upgradeFrom: %s", name, verify.UpgradeFrom)
		}
		if verify.ProwJob != nil && len(verify.ProwJob.Name) == 0 {
			return fmt.Errorf("prow job for %s has no name", name)
		}
	}
	return nil
}

func ReleaseGenerationFromObject(name string, annotations map[string]string) (int64, bool) {
	_, ok := annotations[ReleaseAnnotationSource]
	if !ok {
		return 0, false
	}
	s, ok := annotations[ReleaseAnnotationGeneration]
	if !ok {
		klog.V(4).Infof("Can't check %s, no generation", name)
		return 0, false
	}
	generation, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		klog.V(4).Infof("Can't check %s, generation is invalid: %v", name, err)
		return 0, false
	}
	return generation, true
}

func HashSpecTagImageDigests(is *imagev1.ImageStream) string {
	if HasReferenceSpecTags(is) {
		return hashReferenceSpecTags(is)
	}
	return hashStatusTags(is)
}

func hashStatusTags(is *imagev1.ImageStream) string {
	h := sha256.New()
	tags := make([]imagev1.NamedTagEventList, len(is.Status.Tags))
	copy(tags, is.Status.Tags)
	sort.Slice(tags, func(i, j int) bool { return tags[i].Tag < tags[j].Tag })
	for _, tag := range tags {
		if len(tag.Items) == 0 {
			continue
		}
		latest := tag.Items[0]
		input := latest.Image
		if len(input) == 0 {
			input = latest.DockerImageReference
		}
		h.Write([]byte(input))
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

// hashReferenceSpecTags computes a hash from the spec tags of an imagestream
// whose tags have reference: true. These tags are not imported, so status
// fields are not populated; we hash the From reference instead.
func hashReferenceSpecTags(is *imagev1.ImageStream) string {
	h := sha256.New()
	tags := make([]imagev1.TagReference, len(is.Spec.Tags))
	copy(tags, is.Spec.Tags)
	sort.Slice(tags, func(i, j int) bool { return tags[i].Name < tags[j].Name })
	for _, tag := range tags {
		if tag.From == nil {
			continue
		}
		h.Write([]byte(tag.From.Name))
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}

func TagNames(refs []*imagev1.TagReference) []string {
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		names = append(names, ref.Name)
	}
	return names
}

//go:fix inline
func Int32p(i int32) *int32 {
	return new(i)
}

func ContainsTagReference(tags []*imagev1.TagReference, name string) bool {
	for _, tag := range tags {
		if name == tag.Name {
			return true
		}
	}
	return false
}

// HasReferenceSpecTags returns true if any tag in the imagestream's spec has
// Reference set to true, indicating the payload uses external image references
// rather than imported images.
func HasReferenceSpecTags(is *imagev1.ImageStream) bool {
	for _, tag := range is.Spec.Tags {
		if tag.Reference {
			return true
		}
	}
	return false
}

func FindTagReference(is *imagev1.ImageStream, name string) *imagev1.TagReference {
	for i := range is.Spec.Tags {
		tag := &is.Spec.Tags[i]
		if tag.Name == name {
			return tag
		}
	}
	return nil
}

// SpecTagImportTime returns the time at which the image currently behind the
// named spec tag was imported into the stream.
//
// Layered release tags are pushed by an external build system, so until the
// controller adopts a tag and stamps its own creation timestamp onto it the
// import time is the only signal available for ordering one tag against
// another.  Returns false when the tag has no imported image yet, in which case
// its age is simply unknown.
func SpecTagImportTime(is *imagev1.ImageStream, name string) (time.Time, bool) {
	for i := range is.Status.Tags {
		tag := &is.Status.Tags[i]
		if tag.Tag != name {
			continue
		}
		if len(tag.Items) == 0 {
			return time.Time{}, false
		}
		return tag.Items[0].Created.Time, true
	}
	return time.Time{}, false
}

func FindImageIDForTag(is *imagev1.ImageStream, name string) string {
	for i := range is.Status.Tags {
		tag := &is.Status.Tags[i]
		if tag.Tag == name {
			if len(tag.Items) == 0 {
				return ""
			}
			if len(tag.Conditions) > 0 {
				if IsTagEventConditionNotImported(tag) {
					return ""
				}
			}
			if specTag := FindSpecTag(is.Spec.Tags, name); specTag != nil && (specTag.Generation == nil || *specTag.Generation > tag.Items[0].Generation) {
				return ""
			}
			return tag.Items[0].Image
		}
	}
	return ""
}

func IsTagEventConditionNotImported(event *imagev1.NamedTagEventList) bool {
	for _, condition := range event.Conditions {
		if condition.Type == imagev1.ImportSuccess {
			if condition.Status == corev1.ConditionFalse {
				return true
			}
		}
	}
	return false
}

func FindImagePullSpec(is *imagev1.ImageStream, name string) string {
	for i := range is.Status.Tags {
		tag := &is.Status.Tags[i]
		if tag.Tag == name {
			if len(tag.Items) == 0 {
				if specTag := FindSpecTag(is.Spec.Tags, name); specTag != nil {
					if from := specTag.From; from != nil && from.Kind == "DockerImage" {
						return from.Name
					}
				}
				return ""
			}
			return tag.Items[0].DockerImageReference
		}
	}
	return ""
}

func FindPublicImagePullSpec(is *imagev1.ImageStream, name string) string {
	for i := range is.Status.Tags {
		tag := &is.Status.Tags[i]
		if tag.Tag == name {
			if specTag := FindSpecTag(is.Spec.Tags, name); specTag != nil {
				if from := specTag.From; from != nil && from.Kind == "DockerImage" {
					if len(tag.Items) == 0 || (specTag.Generation != nil && *specTag.Generation >= tag.Items[0].Generation) {
						return from.Name
					}
				}
			}
			if len(tag.Items) == 0 {
				return ""
			}
			if len(is.Status.PublicDockerImageRepository) > 0 {
				return fmt.Sprintf("%s:%s", is.Status.PublicDockerImageRepository, name)
			}
			if strings.HasPrefix(tag.Items[0].DockerImageReference, is.Status.DockerImageRepository) {
				return ""
			}
			return tag.Items[0].DockerImageReference
		}
	}
	return ""
}

// UnsortedSemanticReleaseTags returns the tags in the release as a sortable array, but
// GetTagPhase returns the phase of a tag. It checks the pre-built PayloadPhases
// map first (derived from ReleasePayload conditions), falling back to the
// release.openshift.io/phase annotation on the ImageStream tag.
func GetTagPhase(release *Release, tag *imagev1.TagReference) string {
	if release.PayloadPhases != nil {
		if phase, ok := release.PayloadPhases[tag.Name]; ok {
			return phase
		}
	}
	phase := tag.Annotations[ReleaseAnnotationPhase]
	if len(phase) > 0 {
		klog.Warningf("GetTagPhase falling back to annotation for tag %s/%s:%s (phase=%s, PayloadPhases nil=%v)", release.Target.Namespace, release.Target.Name, tag.Name, phase, release.PayloadPhases == nil)
	}
	return phase
}

// does not sort the array. If phases is specified only tags in the provided phases
// are returned.
func UnsortedSemanticReleaseTags(release *Release, phases ...string) SemanticVersions {
	is := release.Target
	sourceName := fmt.Sprintf("%s/%s", release.Source.Namespace, release.Source.Name)
	versions := make(SemanticVersions, 0, len(is.Spec.Tags))
	for i := range is.Spec.Tags {
		tag := &is.Spec.Tags[i]
		if tag.Annotations[ReleaseAnnotationSource] != sourceName {
			continue
		}

		// if the name has changed, consider the tag abandoned (admin is responsible for cleaning it up)
		if tag.Annotations[ReleaseAnnotationName] != release.Config.Name {
			continue
		}
		if len(phases) > 0 && !slices.Contains(phases, GetTagPhase(release, tag)) {
			continue
		}

		if version, err := semver.Parse(tag.Name); err == nil {
			versions = append(versions, SemanticVersion{Tag: tag, Version: &version})
		} else {
			versions = append(versions, SemanticVersion{Tag: tag})
		}
	}
	return versions
}

func FirstTagWithMajorMinorSemanticVersion(versions SemanticVersions, version semver.Version) *SemanticVersion {
	for i, v := range versions {
		if v.Version == nil {
			continue
		}
		if v.Version.Major == version.Major && v.Version.Minor == version.Minor {
			return &versions[i]
		}
	}
	return nil
}

// SortedReleaseTags returns the tags for a given release in the most appropriate order -
// by creation date for iterative streams, by semantic version for stable and layered streams. If
// phase is specified the list will be filtered.
func SortedReleaseTags(release *Release, phases ...string) []*imagev1.TagReference {
	versions := UnsortedSemanticReleaseTags(release, phases...)
	switch release.Config.As {
	case ReleaseConfigModeStable, ReleaseConfigModeLayered:
		sort.Sort(versions)
		return versions.Tags()
	default:
		tags := versions.Tags()
		sort.Sort(TagReferencesByAge(tags))
		return tags
	}
}

// SortedRawReleaseTags returns the tags for the given release in order of their creation
// if they are in one of the provided phases. Use sortedReleaseTags if you are trying to get the
// most appropriate recent tag. Intended for use only within the release.
func SortedRawReleaseTags(release *Release, phases ...string) []*imagev1.TagReference {
	var tags []*imagev1.TagReference
	for i := range release.Target.Spec.Tags {
		tag := &release.Target.Spec.Tags[i]
		if tag.Annotations[ReleaseAnnotationName] != release.Config.Name {
			continue
		}
		if tag.Annotations[ReleaseAnnotationSource] != fmt.Sprintf("%s/%s", release.Source.Namespace, release.Source.Name) {
			continue
		}
		if slices.Contains(phases, GetTagPhase(release, tag)) {
			tags = append(tags, tag)
		}
	}
	sort.Sort(TagReferencesByAge(tags))
	return tags
}

func FindSpecTag(tags []imagev1.TagReference, name string) *imagev1.TagReference {
	for i, tag := range tags {
		if tag.Name != name {
			continue
		}
		return &tags[i]
	}
	return nil
}

func IsReleaseDelayedForInterval(release *Release, tag *imagev1.TagReference) (bool, string, time.Duration) {
	if release.Config.MinCreationIntervalSeconds == 0 {
		return false, "", 0
	}
	if tag == nil {
		return false, "", 0
	}
	created, err := time.Parse(time.RFC3339, tag.Annotations[ReleaseAnnotationCreationTimestamp])
	if err != nil {
		return false, "", 0
	}
	interval, minInterval := time.Since(created), time.Duration(release.Config.MinCreationIntervalSeconds)*time.Second
	if interval < minInterval {
		return true, fmt.Sprintf("Release %s last tag %s created %s ago (less than minimum interval %s), will not launch new tags", release.Config.Name, tag.Name, interval.Truncate(time.Second), minInterval), minInterval - interval
	}
	return false, "", 0
}

func CountUnreadyReleases(release *Release, tags []*imagev1.TagReference) int {
	unreadyTagCount := 0
	for _, tag := range tags {
		// always skip pinned tags
		if _, ok := tag.Annotations[ReleaseAnnotationKeep]; ok {
			continue
		}
		// check annotations when using the target as tag source
		if release.Config.As != ReleaseConfigModeStable && tag.Annotations[ReleaseAnnotationSource] != fmt.Sprintf("%s/%s", release.Source.Namespace, release.Source.Name) {
			continue
		}
		// if the name has changed, consider the tag abandoned (admin is responsible for cleaning it up)
		if tag.Annotations[ReleaseAnnotationName] != release.Config.Name {
			continue
		}

		switch GetTagPhase(release, tag) {
		case ReleasePhaseFailed, ReleasePhaseRejected, ReleasePhaseAccepted:
			// terminal don't count
		default:
			unreadyTagCount++
		}
	}
	return unreadyTagCount
}

// ReleasePayloadLister provides access to namespace-scoped ReleasePayload listers.
// Both MultiReleasePayloadLister and the generated ReleasePayloadLister satisfy this interface.
type ReleasePayloadLister interface {
	ReleasePayloads(namespace string) releasepayloadlisters.ReleasePayloadNamespaceLister
}

func GetStableReleases(rcCache *lru.Cache, eventRecorder record.EventRecorder, lister *MultiImageStreamLister, rpLister ReleasePayloadLister) (*StableReferences, error) {
	imageStreams, err := lister.List(labels.Everything())
	if err != nil {
		return nil, err
	}

	stable := &StableReferences{}

	for _, stream := range imageStreams {
		r, ok, err := ReleaseDefinition(stream, rcCache, eventRecorder, *lister)
		if err != nil || !ok {
			continue
		}

		if r.Config.As == ReleaseConfigModeStable {
			if rpLister != nil {
				PopulatePayloadPhases(r, rpLister.ReleasePayloads(r.Target.Namespace))
			}
			version, _ := SemverParseTolerant(r.Source.Name)
			stable.Releases = append(stable.Releases, StableRelease{
				Release: r,
				Version: version,
			})
		}
	}

	sort.Sort(stable.Releases)
	return stable, nil
}

func LatestForStream(rcCache *lru.Cache, eventRecorder record.EventRecorder, lister *MultiImageStreamLister, rpLister ReleasePayloadLister, streamName string, constraint semver.Range, relativeIndex int, versionPrefix string) (*Release, *imagev1.TagReference, error) {
	imageStreams, err := lister.List(labels.Everything())
	if err != nil {
		return nil, nil, err
	}
	for _, stream := range imageStreams {
		r, ok, err := ReleaseDefinition(stream, rcCache, eventRecorder, *lister)
		if err != nil || !ok {
			continue
		}
		if r.Config.Name != streamName {
			continue
		}
		if rpLister != nil {
			PopulatePayloadPhases(r, rpLister.ReleasePayloads(r.Target.Namespace))
		}
		// find all accepted tags, then sort by semantic version
		tags := UnsortedSemanticReleaseTags(r, ReleasePhaseAccepted)
		sort.Sort(tags)
		for _, ver := range tags {
			if len(versionPrefix) > 0 && !strings.HasPrefix(ver.Tag.Name, versionPrefix) {
				continue
			}
			if constraint != nil && (ver.Version == nil || !constraint(*ver.Version)) {
				continue
			}
			if relativeIndex > 0 {
				relativeIndex--
				continue
			}
			return r, ver.Tag, nil
		}
		return nil, nil, ErrStreamTagNotFound
	}
	return nil, nil, ErrStreamNotFound
}

func GetImageInfo(releaseInfo ReleaseInfo, architecture, pullSpec string) (*imageInfoConfig, error) {
	// Get the ImageInfo
	imageInfo, err := releaseInfo.ImageInfo(pullSpec, architecture)
	if err != nil {
		return nil, fmt.Errorf("could not get image info for from pullSpec %s: %v", pullSpec, err)
	}
	config := imageInfoConfig{}
	if err := json.Unmarshal([]byte(imageInfo), &config); err != nil {
		return nil, fmt.Errorf("could not unmarshal image info for from pullSpec %s: %v", pullSpec, err)
	}
	return &config, nil
}

func GetVerificationJobs(rcCache *lru.Cache, eventRecorder record.EventRecorder, lister *MultiImageStreamLister, release *Release, releaseTag *imagev1.TagReference, artSuffix string) (map[string]ReleaseVerification, error) {
	config := release.Config
	if config.As != ReleaseConfigModeStable {
		return config.Verify, nil
	}
	var overrides map[string]ReleaseVerification
	if len(config.VerifyByMinor) > 0 && releaseTag != nil {
		if version, err := semver.Parse(releaseTag.Name); err == nil {
			overrides = config.VerifyByMinor[SemverToMajorMinor(version)]
		}
	}
	if artSuffix == "" && len(overrides) == 0 {
		return config.Verify, nil
	}
	jobs := make(map[string]ReleaseVerification)
	maps.Copy(jobs, config.Verify)
	maps.Copy(jobs, overrides)
	if artSuffix == "" {
		return jobs, nil
	}
	version, err := SemverParseTolerant(releaseTag.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get full stable verification jobs: %w", err)
	}
	isName := SemverToMajorMinor(version) + artSuffix
	klog.V(7).Infof("Getting imagestream %s/%s", release.Target.Namespace, isName)
	isLister := lister.ImageStreams(release.Target.Namespace)
	if isLister == nil {
		return nil, fmt.Errorf("failed to get imagestream %s", release.Target.Namespace)
	}
	imageStream, err := isLister.Get(isName)
	if err != nil {
		return nil, fmt.Errorf("failed to get imagestream %s/%s: %w", release.Target.Namespace, isName, err)
	}
	versionedRelease, ok, err := ReleaseDefinition(imageStream, rcCache, eventRecorder, *lister)
	if err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("failed to get release definition from stream %s/%s", release.Target.Namespace, isName)
	}
	for name, verify := range versionedRelease.Config.Verify {
		if _, ok := jobs[name]; !ok && !verify.Optional && verify.AggregatedProwJob == nil && !verify.MultiJobAnalysis {
			verify.Optional = true
			jobs[name] = verify
		}
	}
	return jobs, nil
}

// IsLayeredRelease returns true when the release is configured as a layered
// release. Layered releases are not built or mirrored by the controller; each
// tag points directly at a pre-built image in an external repository.
func IsLayeredRelease(release *Release) bool {
	return release != nil &&
		release.Config != nil &&
		release.Config.As == ReleaseConfigModeLayered
}

// ChangelogGeneration returns the changelog generation mode of a stream. When the
// stream does not configure one, Layered streams default to
// ChangelogGenerationDisabled, because their images are not release payloads, and
// every other mode defaults to ChangelogGenerationFromImageReferences.
func ChangelogGeneration(config *ReleaseConfig) ChangelogGenerationMode {
	if config == nil {
		return ChangelogGenerationFromImageReferences
	}
	if len(config.ChangelogGeneration) > 0 {
		return config.ChangelogGeneration
	}
	if config.As == ReleaseConfigModeLayered {
		return ChangelogGenerationDisabled
	}
	return ChangelogGenerationFromImageReferences
}

// ChangelogEnabled returns true when changelogs should be generated for the
// releases of this stream.
func ChangelogEnabled(config *ReleaseConfig) bool {
	return ChangelogGeneration(config) != ChangelogGenerationDisabled
}

// TagImportComplete returns true when the image stream has finished importing the
// named tag: the tag has an imported image, the most recent import succeeded, and
// the import is not older than the spec tag that triggered it.
func TagImportComplete(is *imagev1.ImageStream, name string) bool {
	return is != nil && len(FindImageIDForTag(is, name)) > 0
}

// ChangelogImageReady returns true when the image behind a release tag can be
// inspected to build a changelog. Changelogs are generated from the image
// digests, so a tag that is still importing, or whose import failed, resolves to
// a pull spec that cannot be read yet. Reference release tags are never imported
// into the release image stream, they are read straight from the external
// repository, so they are ready as soon as the tag exists.
func ChangelogImageReady(release *Release, tag *imagev1.TagReference) bool {
	if release == nil || tag == nil {
		return false
	}
	if IsReferenceReleaseTag(release, tag) {
		return true
	}
	return TagImportComplete(release.Target, tag.Name)
}

// LayeredReleaseImage returns the external image that a layered release tag
// was created from. Layered tags are reference tags whose "from" is the
// pre-built image pushed by the build system, so the source of the tag is the
// pull spec of the payload. Returns an empty string when the tag does not
// reference a DockerImage.
func LayeredReleaseImage(tag *imagev1.TagReference) string {
	if tag == nil || tag.From == nil || tag.From.Kind != "DockerImage" {
		return ""
	}
	return tag.From.Name
}

// LayeredImageEnvVar returns the name of the environment variable that the
// image of a layered release should be injected into. A non-empty override
// from the verification step wins over the stream wide configuration, which in
// turn wins over DefaultLayeredImageEnvVar.
func LayeredImageEnvVar(release *Release, override string) string {
	if len(override) > 0 {
		return override
	}
	if release != nil && release.Config != nil && len(release.Config.LayeredImageEnvVar) > 0 {
		return release.Config.LayeredImageEnvVar
	}
	return DefaultLayeredImageEnvVar
}

// IsReferenceRelease returns true when the release is configured to use
// external image references (reference: true spec tags) backed by an
// external ReferenceRelease repository.
func IsReferenceRelease(release *Release) bool {
	return release.Source != nil &&
		HasReferenceSpecTags(release.Source) &&
		release.Config != nil &&
		release.Config.ReferenceRelease != nil
}

// IsReferenceReleaseTag returns true when an individual existing tag was
// created as a reference-based tag (its own Reference field is true) and
// the release config includes a ReferenceRelease. This should be used when
// processing already-tagged releases to avoid misclassifying legacy tags that
// remain in a stream after it has been converted to reference-based.
func IsReferenceReleaseTag(release *Release, tag *imagev1.TagReference) bool {
	return tag != nil &&
		tag.Reference &&
		release.Config != nil &&
		release.Config.ReferenceRelease != nil
}

// ResolveImageReference returns the OverrideCLIImage from the release config,
// resolving it against the given imagestream when the release is
// reference-based. For reference releases, the status tag event may have no
// "image" (digest) field; in that case the dockerImageReference is returned
// instead. For non-reference releases the OverrideCLIImage is returned as-is.
func ResolveImageReference(release *Release, is *imagev1.ImageStream) string {
	if release == nil || release.Config == nil {
		return ""
	}
	image := release.Config.OverrideCLIImage
	if len(image) == 0 || is == nil || !IsReferenceRelease(release) {
		return image
	}
	for _, statusTag := range is.Status.Tags {
		if len(statusTag.Items) == 0 {
			continue
		}
		item := statusTag.Items[0]
		if item.Image == image || item.DockerImageReference == image {
			if len(item.Image) == 0 && len(item.DockerImageReference) > 0 {
				return item.DockerImageReference
			}
			return image
		}
	}
	return image
}

// ResolveCLIImage determines the CLI image to use for job creation.
// For reference-based releases the CLI image is taken from the mirror's spec
// tag "cli"; for traditional releases it comes from the mirror's
// DockerImageRepository. An explicit OverrideCLIImage always takes precedence.
func ResolveCLIImage(release *Release, mirror *imagev1.ImageStream) (string, error) {
	if mirror == nil {
		return "", fmt.Errorf("unable to determine CLI image: mirror imagestream is nil")
	}
	if len(release.Config.OverrideCLIImage) > 0 {
		return ResolveImageReference(release, mirror), nil
	}
	if IsReferenceRelease(release) {
		if cliTag := FindSpecTag(mirror.Spec.Tags, "cli"); cliTag != nil && cliTag.From != nil && cliTag.From.Kind == "DockerImage" {
			return cliTag.From.Name, nil
		}
		return "", fmt.Errorf("unable to determine CLI image for reference release: ensure a 'cli' spec tag exists in the mirror imagestream %s/%s", mirror.Namespace, mirror.Name)
	}
	if len(mirror.Status.DockerImageRepository) == 0 {
		return "", fmt.Errorf("unable to determine CLI image: mirror imagestream %s/%s has no DockerImageRepository", mirror.Namespace, mirror.Name)
	}
	return fmt.Sprintf("%s:cli", mirror.Status.DockerImageRepository), nil
}

// ReleasePullSpec returns the correct pull spec for a release payload tag.
// For reference-based tags the payload lives in the external ReferenceRepository;
// for traditional tags it lives in the Target imagestream.
// Pass the actual tag reference so that legacy tags in a transitioning stream
// are resolved against the local Target rather than the external repository.
// Returns an empty string if tag is nil.
func ReleasePullSpec(release *Release, tag *imagev1.TagReference) string {
	if tag == nil {
		return ""
	}
	if IsReferenceReleaseTag(release, tag) {
		if release.Config.ReferenceRelease.PullRepository == "" {
			return ""
		}
		return fmt.Sprintf("%s:%s", release.Config.ReferenceRelease.PullRepository, ReferencePayloadTag(tag.Name))
	}
	if release.Target.Status.PublicDockerImageRepository == "" {
		return ""
	}
	return release.Target.Status.PublicDockerImageRepository + ":" + tag.Name
}
