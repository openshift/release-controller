package jira

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	jiraBaseClient "github.com/andygrunwald/go-jira"
	"github.com/openshift-eng/jira-lifecycle-plugin/pkg/helpers"
	releasecontroller "github.com/openshift/release-controller/pkg/release-controller"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/jira"
	"sigs.k8s.io/prow/pkg/plugins"
)

const (
	// postMergeVerificationLabel is the label that is added to a JIRA issue when a PR is merged
	// without pre-merge verification. This allows us to filter issues that need to be manually verified.
	postMergeVerificationLabel = "post-merge-verification"
)

type githubClient interface {
	GetIssueLabels(org, repo string, number int) ([]github.Label, error)
	CreateComment(org, repo string, number int, comment string) error
	ListIssueComments(org, repo string, number int) ([]github.IssueComment, error)
	GetPullRequest(org, repo string, number int) (*github.PullRequest, error)
}
type Verifier struct {
	// jiraClient is used to retrieve external issue links and mark QA reviewed issues as VERIFIED
	jiraClient jira.Client
	// ghClient is used to retrieve comments on a bug's PR
	ghClient githubClient
	// pluginConfig is used to check whether a repository allows approving reviews as LGTM
	pluginConfig *plugins.Configuration
}

// NewVerifier returns a Verifier configured with the provided github and jira clients and the provided pluginConfig
func NewVerifier(jiraClient jira.Client, ghClient githubClient, pluginConfig *plugins.Configuration) *Verifier {
	return &Verifier{
		jiraClient:   jiraClient,
		ghClient:     ghClient,
		pluginConfig: pluginConfig,
	}
}

type pr struct {
	org   string
	repo  string
	prNum int
}

func isManagedGitHubOrg(org string) bool {
	for _, managedOrg := range []string{"openshift", "openshift-eng", "osac-project", "red-hat-storage", "openshift-kni", "quay"} {
		if strings.EqualFold(org, managedOrg) {
			return true
		}
	}
	return false
}

func issueTargetReleaseCheck(issue *jiraBaseClient.Issue, tagRelease string, tagName string) (bool, error) {
	targetVersion, err := helpers.GetIssueTargetVersion(issue)
	if err != nil {
		klog.Warningf("Failed to get the target version for issue: %s", issue.Key)
		return true, nil
	}
	if targetVersion == nil {
		klog.Warningf("Issue %s does not have a target release", issue.Key)
		return true, nil
	}
	if len(targetVersion) > 1 {
		klog.Warningf("Issue %s has multiple target releases", issue.Key)
		return true, nil
	}
	element := targetVersion[0]
	issueSplitVer := strings.Split(element.Name, ".")
	if len(issueSplitVer) < 2 {
		return true, fmt.Errorf("issue %s: length of target release `%s` after split by `.` is less than 2", issue.ID, element.Name)
	}
	issueRelease := fmt.Sprintf("%s.%s", issueSplitVer[0], issueSplitVer[1])
	if issueRelease != tagRelease {
		klog.Infof("Issue %s is in different release (%s) than tag %s", issue.Key, issueRelease, tagName)
		return true, nil
	}
	return false, nil
}

func hasLabel(labels []github.Label, name string) bool {
	for _, label := range labels {
		if label.Name == name {
			return true
		}
	}
	return false
}

// hasJiraLabel checks if a JIRA issue already has the specified label
func hasJiraLabel(issue *jiraBaseClient.Issue, labelName string) bool {
	if issue.Fields == nil || issue.Fields.Labels == nil {
		return false
	}
	return slices.Contains(issue.Fields.Labels, labelName)
}

func (c *Verifier) commentOnPR(extPR pr, message string) (error, bool) {
	// Get the comments from that PR
	comments, err := c.ghClient.ListIssueComments(extPR.org, extPR.repo, extPR.prNum)
	if err != nil {
		return err, false
	}
	// Check to see if the same message has already been posted.
	// Also check the legacy message format ("accepted release") to avoid duplicates
	// after the wording change from "Fix included in accepted release" to "Fix included in release".
	legacyMessage := strings.Replace(message, "in release ", "in accepted release ", 1)
	for _, comment := range comments {
		if strings.Contains(comment.Body, message) || strings.Contains(comment.Body, legacyMessage) {
			return nil, true
		}
	}
	// If the message hasn't already been posted, post it.
	err = c.ghClient.CreateComment(extPR.org, extPR.repo, extPR.prNum, message)
	if err != nil {
		return err, false
	}
	return nil, true
}

// addJiraLabel adds a label to a JIRA issue if it doesn't already exist
func (c *Verifier) addJiraLabel(issue *jiraBaseClient.Issue, labelName string) error {
	if hasJiraLabel(issue, labelName) {
		klog.V(4).Infof("Issue %s already has label '%s'; skipping", issue.Key, labelName)
		return nil
	}

	// Create a copy of existing labels and append the new one
	existingLabels := make([]string, len(issue.Fields.Labels))
	copy(existingLabels, issue.Fields.Labels)
	updatedLabels := append(existingLabels, labelName)

	// Create update issue struct
	tmpIssue := &jiraBaseClient.Issue{
		Key: issue.Key,
		Fields: &jiraBaseClient.IssueFields{
			Labels: updatedLabels,
		},
	}

	// Execute the update
	if _, err := c.jiraClient.UpdateIssue(tmpIssue); err != nil {
		return fmt.Errorf("failed to add label '%s' to issue %s: %w", labelName, issue.Key, err)
	}

	klog.V(4).Infof("Added label '%s' to issue %s", labelName, issue.Key)
	return nil
}

func (c *Verifier) verifyExtPRs(issue *jiraBaseClient.Issue, extPRs []pr, errs *[]error, tagName string) (ticketMessage string, isSuccess, verifiedLater bool) {
	var success bool
	message := fmt.Sprintf("Fix included in release %s", tagName)
	var unApprovedPRs []pr
	if !strings.EqualFold(issue.Fields.Status.Name, jira.StatusOnQA) && !strings.EqualFold(issue.Fields.Status.Name, jira.StatusModified) {
		klog.V(4).Infof("Issue %s is in %s status; ignoring", issue.Key, issue.Fields.Status.Name)
		return message, false, false
	} else {
		for _, extPR := range extPRs {
			labels, err := c.ghClient.GetIssueLabels(extPR.org, extPR.repo, extPR.prNum)
			if err != nil {
				exists := false
				for _, tmpErr := range *errs {
					if tmpErr.Error() == "Internal Error on Automation" {
						exists = true
						break
					}
				}
				if !exists {
					*errs = append(*errs, fmt.Errorf("internal Error on Automation")) //nolint:staticcheck
				}
				klog.Warning(err)
				return "", false, false
			}
			qeApproved := hasLabel(labels, "qe-approved")
			verified := hasLabel(labels, "verified")
			verifiedLater = hasLabel(labels, "verified-later")

			// For some time we'll need to support both the "old" and "new" methods...
			// When a PR is labeled with "qe-approved", check for the pre-merge verification labels, which will take precedence,
			// When we encounter the "verified" or "verified-later" labels, we need to react accordingly...
			// Any PR's labeled with "verified-later" must also have the "verified" label, by definition, in order for the PR to have merged.
			// In this situation, we will not move the Jira issue to "VERIFIED".
			// PR's that have the "verified" follow the same behavior as "qe-approved" and move the Jira issue to "VERIFIED".
			if qeApproved {
				if verifiedLater && verified {
					unApprovedPRs = append(unApprovedPRs, extPR)
				}
			} else if verified {
				// The "new" method will deal with the pre-merge verification labels instead...
				if verifiedLater {
					unApprovedPRs = append(unApprovedPRs, extPR)
				}
			} else {
				// This is the "old" method which will eventually be going away...
				unApprovedPRs = append(unApprovedPRs, extPR)
			}

			// Comment on the PR saying that this PR is included in the release
			prError, prSuccess := c.commentOnPR(extPR, message)
			if !prSuccess {
				klog.Warningf("Failed to comment to PR [%s/%s#%d]: %v", extPR.org, extPR.repo, extPR.prNum, prError)
			}
		}
	}
	if len(unApprovedPRs) > 0 || len(*errs) > 0 {
		message = fmt.Sprintf("%s\nJira issue will not be automatically moved to %s for the following reasons:", message, jira.StatusVerified)
		for _, extPR := range unApprovedPRs {
			message = fmt.Sprintf("%s\n- PR %s/%s#%d not approved by the QA Contact", message, extPR.org, extPR.repo, extPR.prNum)
		}
		for _, err := range *errs {
			message = fmt.Sprintf("%s\n- %s", message, err)
		}
		message = fmt.Sprintf("%s\n\nThis issue must now be manually moved to VERIFIED", message)
		qaContact, err := helpers.GetIssueQaContact(issue)
		if qaContact != nil && err == nil {
			message = fmt.Sprintf("%s by %s", message, qaContact.DisplayName)
		}

		// For the legacy behaviour, a lack of qe approval is effectively verified later.
		verifiedLater = true
	} else {
		success = true
	}
	if success {
		message = fmt.Sprintf("%s\nAll linked GitHub PRs have been approved by a QA contact; updating bug status to VERIFIED", message)
	}
	return message, success, verifiedLater
}

// refreshChildPRs checks for child bugs of the given issue and, for each
// child that has a GitHub PR carrying the "jira/invalid-bug" label, posts a
// "/jira refresh" comment so the jira-lifecycle-plugin re-evaluates the bug
// status.  This is best-effort: errors are logged but never propagated to the
// caller.
func (c *Verifier) refreshChildPRs(issue *jiraBaseClient.Issue) {
	if issue.Fields == nil || len(issue.Fields.IssueLinks) == 0 {
		klog.V(4).Infof("No issue links found for %s; skipping child-PR refresh", issue.Key)
		return
	}

	refreshed := sets.New[string]()
	for _, link := range issue.Fields.IssueLinks {
		var childIssue *jiraBaseClient.Issue
		// Mirror the jira-lifecycle-plugin's dependency detection,
		// but from the parent's perspective (reversed direction).
		if link.Type.Name == "Blocks" && link.OutwardIssue != nil {
			childIssue = link.OutwardIssue
		} else if link.Type.Name == "Depend" && link.InwardIssue != nil {
			childIssue = link.InwardIssue
		} else {
			continue
		}
		childKey := childIssue.Key
		klog.V(4).Infof("Found child bug %s for %s; checking for PRs to refresh", childKey, issue.Key)

		remoteLinks, err := c.jiraClient.GetRemoteLinks(childKey)
		if err != nil {
			klog.Warningf("Failed to get remote links for child %s: %v", childKey, err)
			continue
		}

		for _, rl := range remoteLinks {
			if !strings.HasPrefix(rl.Object.URL, "https://github.com/") {
				continue
			}
			org, repo, num, err := PullFromIdentifier(rl.Object.URL)
			if err != nil {
				klog.V(4).Infof("Skipping non-PR remote link for child %s: %v", childKey, err)
				continue
			}

			// Deduplicate: Jira may list the same PR in multiple remote
			// links for a single child bug.  Skip if we already refreshed.
			prKey := fmt.Sprintf("%s/%s#%d", strings.ToLower(org), strings.ToLower(repo), num)
			if refreshed.Has(prKey) {
				continue
			}
			refreshed.Insert(prKey)

			if !isManagedGitHubOrg(org) {
				klog.V(4).Infof("Skipping PR %s/%s#%d for child %s: org not in allowlist", org, repo, num, childKey)
				continue
			}

			// Skip PRs that are closed or merged to avoid unnecessary
			// comments and API calls (AlexNPavel review feedback).
			prObj, err := c.ghClient.GetPullRequest(org, repo, num)
			if err != nil {
				klog.Warningf("Failed to get PR state for %s/%s#%d: %v", org, repo, num, err)
				refreshed.Delete(prKey)
				continue
			}
			if prObj.State != github.PullRequestStateOpen {
				klog.V(4).Infof("PR %s/%s#%d is %s; skipping refresh", org, repo, num, prObj.State)
				continue
			}

			labels, err := c.ghClient.GetIssueLabels(org, repo, num)
			if err != nil {
				klog.Warningf("Failed to get labels for PR %s/%s#%d: %v", org, repo, num, err)
				refreshed.Delete(prKey)
				continue
			}
			if !hasLabel(labels, "jira/invalid-bug") {
				klog.V(4).Infof("PR %s/%s#%d does not have jira/invalid-bug label; skipping", org, repo, num)
				continue
			}

			if err := c.ghClient.CreateComment(org, repo, num, "/jira refresh"); err != nil {
				klog.Warningf("Failed to comment /jira refresh on PR %s/%s#%d: %v", org, repo, num, err)
				refreshed.Delete(prKey)
				continue
			}
			klog.Infof("Posted /jira refresh on PR %s/%s#%d for child %s", org, repo, num, childKey)
		}
	}
}

// VerifyIssues takes a list of jira issues IDs and for each issue changes the status to VERIFIED if the issue was
// reviewed and lgtm'd by the bug's QA Contact

func (c *Verifier) commentIssue(errs *[]error, issue *jiraBaseClient.Issue, message string) {
	if message == "" {
		return
	}
	for _, comment := range issue.Fields.Comments.Comments {
		// if a ticket is on the verified state but does not contain a comment from the bot, it will add one
		// if a manually verified ticket is already commented, we won't check the message body
		if (comment.Body == message || strings.EqualFold(issue.Fields.Status.Name, jira.StatusVerified)) && (comment.Author.Name == "openshift-crt-jira-release-controller" || comment.Author.EmailAddress == "brawilli+openshift-crt-jira-release-controller@redhat.com" || comment.Author.EmailAddress == "brawilli@redhat.com" || comment.Author.EmailAddress == "openshift-release-controller-jira-bot@redhat.com") {
			return
		}
	}

	restrictedComment := &jiraBaseClient.CommentVisibility{
		Type:  "group",
		Value: "Red Hat Employee",
	}
	if _, err := c.jiraClient.AddComment(issue.ID, &jiraBaseClient.Comment{Body: message, Visibility: *restrictedComment}); err != nil {
		*errs = append(*errs, fmt.Errorf("failed to comment on issue %s: %w", issue.ID, err))
	}
}

func (c *Verifier) SetFeatureFixedVersions(issues sets.Set[string], tagName, version string) []error {
	errs := []error{}
	for featureID := range issues {
		feature, err := c.jiraClient.GetIssue(featureID)
		if jira.JiraErrorStatusCode(err) == 403 {
			klog.Warningf("Permissions error getting issue %s; ignoring", featureID)
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to get jira ID %s: %w", featureID, err))
			continue
		}
		links, err := c.jiraClient.GetRemoteLinks(feature.ID)
		if err != nil {
			klog.Warningf("[%s] Unexpected error listing external links: %v", featureID, err)
			errs = append(errs, fmt.Errorf("searching for external tracker links for issue %s: %w", featureID, err))
			continue
		}
		// Should this feature have it's FeatureVersion set, default to true unless we prove otherwise...
		fullyMerged := true
		for _, link := range links {
			identifier := strings.TrimPrefix(link.Object.URL, "https://github.com/")
			parts := strings.Split(identifier, "/")
			if len(parts) >= 3 && parts[2] != "pull" {
				// this is not a github link
				continue
			}
			if len(parts) != 4 && (len(parts) != 5 || parts[4] != "" && parts[4] != "files") && (len(parts) != 6 || ((parts[4] != "files" || parts[5] != "") && parts[4] != "commits")) {
				klog.Warningf("[%s] Unexpected error splitting github URL for external link: %q.", featureID, identifier)
				continue
			}
			org, repo := parts[0], parts[1]
			number, err := strconv.Atoi(parts[3])
			if err != nil {
				klog.Warningf("Unexpected error splitting github URL for Jira (%s) external link: could not parse %s as number: %v", featureID, parts[3], err)
				continue
			}
			// Allows processing of openshift specific repos, as needed...
			if !slices.Contains([]string{"openshift"}, org) {
				klog.Warningf("[%s] Not processing PR from repo: %q", featureID, fmt.Sprintf("%s/%s#%d", org, repo, number))
				continue
			}
			pullRequest, err := c.ghClient.GetPullRequest(org, repo, number)
			if err != nil {
				klog.Warningf("[%s] Unexpected error checking merge state of related pull request (https://github.com/%s/%s/pull/%d): %v", featureID, org, repo, number, err)
				continue
			}
			fullyMerged = fullyMerged && pullRequest.Merged
		}
		fixVersion, err := c.determineFixVersion(feature, version)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if feature.Fields == nil || len(feature.Fields.FixVersions) == 0 {
			tmpIssue := &jiraBaseClient.Issue{
				Key: feature.Key,
				Fields: &jiraBaseClient.IssueFields{
					FixVersions: []*jiraBaseClient.FixVersion{{Name: fixVersion}},
				},
			}
			if fullyMerged {
				if _, err := c.jiraClient.UpdateIssue(tmpIssue); err != nil {
					errs = append(errs, fmt.Errorf("unable to update fix versions for feature %s: %v", featureID, err))
					continue
				}
				c.commentIssue(&errs, feature, fmt.Sprintf("Feature included in release %s; setting FixVersions to %s", tagName, version))
				klog.V(4).Infof("Jira feature issue %s Fix Versions updated to %s", feature.Key, fixVersion)
			} else {
				c.commentIssue(&errs, feature, fmt.Sprintf("Feature partially included in release %s", tagName))
				klog.V(4).Infof("Jira feature issue %s partially included in release: %s", feature.Key, tagName)
			}
		} else {
			versions := []string{}
			for _, v := range feature.Fields.FixVersions {
				versions = append(versions, v.Name)
			}
			klog.V(4).Infof("Jira feature issue %s already set to [%s]; not updating", feature.Key, strings.Join(versions, ","))
		}
	}
	return errs
}

func (c *Verifier) VerifyIssues(issues []string, tagName string) []error {
	tagSemVer, err := releasecontroller.SemverParseTolerant(tagName)
	if err != nil {
		return []error{fmt.Errorf("failed to parse tag `%s` semver: %w", tagName, err)}
	}
	tagRelease := releasecontroller.SemverToMajorMinor(tagSemVer)
	jiraPRs, errs := getPRs(issues, c.jiraClient)
	for issueID, extPRs := range jiraPRs {
		issue, err := c.jiraClient.GetIssue(issueID)
		if jira.JiraErrorStatusCode(err) == 403 {
			klog.Warningf("Permissions error getting issue %s; ignoring", issueID)
			continue
		}
		if jira.JiraErrorStatusCode(err) == 404 {
			klog.Warningf("Invalid jira issue %s; ignoring", issueID)
			continue
		}
		if err != nil {
			exists := false
			for _, tmpErr := range errs {
				if tmpErr.Error() == "Internal Error on Automation" {
					exists = true
					break
				}
			}
			if !exists {
				errs = append(errs, fmt.Errorf("Internal Error on Automation")) //nolint:staticcheck
			}
			klog.Warningf("unable to get jira ID %s: %v", issueID, err)
			continue
		}
		checkTargetRelease, tagError := issueTargetReleaseCheck(issue, tagRelease, tagName)
		if checkTargetRelease {
			if tagError == nil {
				// the issue does not have a release tag
				continue
			}
			// the release tag format is not as expected
			errs = append(errs, tagError)
			continue
		}
		message, success, verifyLater := c.verifyExtPRs(issue, extPRs, &errs, tagName)
		if !strings.EqualFold(issue.Fields.Status.Name, jira.StatusOnQA) && !strings.EqualFold(issue.Fields.Status.Name, jira.StatusModified) {
			if strings.EqualFold(issue.Fields.Status.Name, jira.StatusVerified) {
				c.commentIssue(&errs, issue, message)
			}
			continue
		}

		c.commentIssue(&errs, issue, message)

		if success {
			// Ensure we're not duplicating messages
			if !strings.EqualFold(issue.Fields.Status.Name, jira.StatusVerified) {
				klog.V(4).Infof("Updating issue %s (current status %s) to VERIFIED status", issue.ID, issue.Fields.Status.Name)
				if err := c.jiraClient.UpdateStatus(issue.ID, jira.StatusVerified); err != nil {
					errs = append(errs, fmt.Errorf("failed to update status for issue %s: %w", issue.Key, err))
				} else {
					// Best-effort: refresh child PRs that may be blocked
					// by a stale jira/invalid-bug label now that this parent
					// bug has transitioned to VERIFIED.
					c.refreshChildPRs(issue)
				}
			}
		} else {
			klog.V(4).Infof("Jira issue %s (current status %s) not approved by QA contact", issue.Key, issue.Fields.Status.Name)
			if verifyLater {
				// Add the post-merge-verification label
				if err := c.addJiraLabel(issue, postMergeVerificationLabel); err != nil {
					errs = append(errs, fmt.Errorf("failed to add %s label to issue %s: %w", postMergeVerificationLabel, issue.Key, err))
				}

				// Ensure we're not duplicating messages
				if !strings.EqualFold(issue.Fields.Status.Name, jira.StatusOnQA) {
					klog.V(4).Infof("Updating issue %s (current status %s) to ON_QA status", issue.ID, issue.Fields.Status.Name)
					if err := c.jiraClient.UpdateStatus(issue.ID, jira.StatusOnQA); err != nil {
						errs = append(errs, fmt.Errorf("failed to update status for issue %s: %w", issue.Key, err))
					}
				}
			}
		}
	}
	return errs
}

// TODO - this should be moved to the jira-lifecycle-plugin
type identifierNotForPull struct {
	identifier string
}

// TODO - this should be moved to the jira jira-lifecycle-plugin
func (i identifierNotForPull) Error() string {
	return fmt.Sprintf("identifier %q is not for a pull request", i.identifier)
}

// TODO - this should be moved to the jira-lifecycle-plugin
func PullFromIdentifier(identifier string) (org, repo string, num int, err error) {
	identifier = strings.TrimPrefix(identifier, "https://github.com/")
	parts := strings.Split(identifier, "/")
	if len(parts) >= 3 && parts[2] != "pull" {
		return "", "", 0, &identifierNotForPull{identifier: identifier}
	}
	if len(parts) != 4 && (len(parts) != 5 || (parts[4] != "" && parts[4] != "files")) && (len(parts) != 6 || parts[4] != "files" || parts[5] != "") {
		return "", "", 0, fmt.Errorf("invalid pull identifier with %d parts: %q", len(parts), identifier)
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil {
		return "", "", 0, fmt.Errorf("invalid pull identifier: could not parse %s as number: %w", parts[3], err)
	}

	return parts[0], parts[1], number, nil
}

// getPRs identifies jira issues and the associated github PRs fixed in a release from
// a given issue-list generated by `oc adm release info --bugs=git-cache-path --ouptut=name from-tag to-tag`
func getPRs(input []string, jiraClient jira.Client) (map[string][]pr, []error) {
	jiraPRs := make(map[string][]pr)
	var errs []error
	for _, jiraID := range input {
		extBugs, err := jiraClient.GetRemoteLinks(jiraID)
		if jira.JiraErrorStatusCode(err) == 403 {
			klog.Warningf("Permissions error getting issue %s; ignoring", jiraID)
			continue
		}
		if jira.JiraErrorStatusCode(err) == 404 {
			klog.Warningf("Invalid jira issue %s; ignoring", jiraID)
			continue
		}
		if err != nil {
			exists := false
			for _, tmpErr := range errs {
				if tmpErr.Error() == "Internal Error on Automation" {
					exists = true
					break
				}
			}
			if !exists {
				errs = append(errs, fmt.Errorf("Internal Error on Automation")) //nolint:staticcheck
			}
			klog.Warningf("failed to get external bugs for jira issue %s: %v", jiraID, err)
			continue
		}
		foundPR := false
		for _, extBug := range extBugs {
			if strings.HasPrefix(extBug.Object.URL, "https://github.com/") {
				org, repo, num, err := PullFromIdentifier(extBug.Object.URL)
				if err != nil {
					klog.Warningf("failed to parse PR details from the identifier")
					continue
				}
				if !isManagedGitHubOrg(org) {
					klog.V(4).Infof("Skipping PR %s/%s#%d for issue %s: org not in allowlist", org, repo, num, jiraID)
					continue
				}
				if existingPRs, ok := jiraPRs[jiraID]; ok {
					jiraPRs[jiraID] = append(existingPRs, pr{org: org, repo: repo, prNum: num})
				} else {
					jiraPRs[jiraID] = []pr{{org: org, repo: repo, prNum: num}}
				}
				foundPR = true
			}
		}
		if !foundPR {
			// sometimes people ignore the bot and manually change the jira tags, resulting in an issue not being linked; ignore these
			klog.V(5).Infof("Failed to identify associated GitHub PR for jira issue %s", jiraID)
		}
	}
	return jiraPRs, errs
}

func (c *Verifier) determineFixVersion(feature *jiraBaseClient.Issue, version string) (string, error) {
	versions, err := c.jiraClient.GetProjectVersions(feature.Fields.Project.Key)
	if jira.JiraErrorStatusCode(err) == 403 {
		return "", fmt.Errorf("permissions error getting project versions for jira issue: %s; ignoring", feature.Key)
	}
	if err != nil {
		return "", fmt.Errorf("unable to get project versions for jira issue %q: %w", feature.Key, err)
	}
	pieces := strings.Split(version, ".")
	variants := []string{
		// Exact match is always preferred
		version,
		// Followed by an exact match that has a prefix
		fmt.Sprintf("openshift-%s", version),
	}
	// The current implementation only sends 1 of 2 types of versions (X.Y.0 or X.Y.z).
	// For the "Dot Zero" releases only, we'll check for a matching X.Y variants as well...
	if len(pieces) >= 3 && pieces[2] == "0" {
		variants = append(variants, fmt.Sprintf("%s.%s", pieces[0], pieces[1]))
		variants = append(variants, fmt.Sprintf("openshift-%s.%s", pieces[0], pieces[1]))
	}
	for _, variant := range variants {
		for _, v := range versions {
			if v.Name == variant {
				return v.Name, nil
			}
		}
	}
	// If no match is found, return the version we calculated
	return version, nil
}

type RateLimitInfo struct {
	Data map[string]int
}

func (m *RateLimitInfo) JiraBackoff(min, max time.Duration, attemptNum int, resp *http.Response) time.Duration {
	if m.Data != nil && resp != nil {
		if resp.StatusCode == http.StatusTooManyRequests {
			nodeId, isSet := getResponseHeaderString(resp, "x-anodeid")
			if !isSet {
				return simpleBackOff(min, max, attemptNum)
			}
			interval, isSet := getResponseHeaderInt(resp, "x-ratelimit-interval-seconds")
			if !isSet {
				return simpleBackOff(min, max, attemptNum)
			}
			fillRate, isSet := getResponseHeaderInt(resp, "x-ratelimit-fillrate")
			if !isSet {
				return simpleBackOff(min, max, attemptNum)
			}
			retryAfter, isSet := getResponseHeaderInt(resp, "Retry-After")
			if !isSet {
				return simpleBackOff(min, max, attemptNum)
			}
			m.Data[nodeId] = retryAfter
			if sumMapValues(m.Data) == 0 {
				rateLimit := interval / fillRate
				return time.Duration(rateLimit) * time.Second
			}
		}
	}
	return simpleBackOff(min, max, attemptNum)
}

func getResponseHeaderInt(resp *http.Response, key string) (int, bool) {
	if resp.Header.Get(key) != "" {
		value, err := strconv.Atoi(resp.Header.Get(key))
		if err == nil {
			return value, true
		}
	}
	return 0, false
}

func getResponseHeaderString(resp *http.Response, key string) (string, bool) {
	if resp.Header.Get(key) != "" {
		return resp.Header.Get(key), true
	}
	return "", false
}

func sumMapValues(m map[string]int) int {
	var sum int
	for _, value := range m {
		sum += value
	}
	return sum
}

func simpleBackOff(min, max time.Duration, attemptNum int) time.Duration {
	mult := math.Pow(2, float64(attemptNum)) * float64(min)
	sleep := time.Duration(mult)
	if float64(sleep) != mult || sleep > max {
		sleep = max
	}
	return sleep
}
