package jira

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/andygrunwald/go-jira"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/prow/pkg/github"
	"sigs.k8s.io/prow/pkg/github/fakegithub"
	"sigs.k8s.io/prow/pkg/jira/fakejira"
	"sigs.k8s.io/prow/pkg/plugins"
)

type jiraFakeClientData struct {
	issues        []*jira.Issue
	remoteLinks   []jira.RemoteLink
	existingLinks map[string][]jira.RemoteLink
	transitions   []jira.Transition
}

type gitHubFakeClientData struct {
	issueLabelsExisting []string
	pullRequests        map[int]*github.PullRequest
}

type expectedResult struct {
	errors                           []error
	status                           string
	message                          string
	fixVersion                       string
	expectPostMergeVerificationLabel bool
}

type fakeGHClient struct {
	GetIssueLabelsError  error
	GetPullRequestError  error
	GetPullRequestErrors int
	CreateCommentError   error
	CreateCommentErrors  int
	*fakegithub.FakeClient
}

func (f fakeGHClient) GetIssueLabels(owner, repo string, number int) ([]github.Label, error) {
	if f.GetIssueLabelsError != nil {
		return nil, f.GetIssueLabelsError
	}
	return f.FakeClient.GetIssueLabels(owner, repo, number)
}

func (f *fakeGHClient) GetPullRequest(owner, repo string, number int) (*github.PullRequest, error) {
	if f.GetPullRequestErrors > 0 {
		f.GetPullRequestErrors--
		return nil, f.GetPullRequestError
	}
	return f.FakeClient.GetPullRequest(owner, repo, number)
}

func (f *fakeGHClient) CreateComment(owner, repo string, number int, comment string) error {
	if f.CreateCommentErrors > 0 {
		f.CreateCommentErrors--
		return f.CreateCommentError
	}
	return f.FakeClient.CreateComment(owner, repo, number, comment)
}

// TestCommentOnPR tests the commentOnPR method.
func TestCommentOnPR(t *testing.T) {
	// Set up the mock GitHub client with an empty map of comments
	mockClient := fakegithub.NewFakeClient()

	// Set up the Verifier instance with the mock GitHub client
	verifier := &Verifier{ghClient: mockClient}

	// Create a mock PR and message
	extPR := pr{org: "testOrg", repo: "testRepo", prNum: 1}
	message := "test message"

	// Test the case where the message doesn't already exist
	err, created := verifier.commentOnPR(extPR, message)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if !created {
		t.Errorf("Expected comment to be created, but it wasn't")
	}

	// Test the case where the message already exists
	err, created = verifier.commentOnPR(extPR, message)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if !created {
		t.Errorf("Unexpected result while checking an already commented PR")
	}
}

// TestCommentOnPRLegacyDedupe tests that commentOnPR does not post a duplicate
// comment when an existing comment uses the legacy "accepted release" wording,
// after the message was changed to "Fix included in release".
func TestCommentOnPRLegacyDedupe(t *testing.T) {
	tagName := "4.20.0-0.nightly-2026-04-01-022028"
	newMessage := fmt.Sprintf("Fix included in release %s", tagName)
	legacyMessage := fmt.Sprintf("Fix included in accepted release %s", tagName)

	// Seed the fake client with an existing comment using the legacy wording
	existingComments := map[int][]github.IssueComment{
		1: {{Body: legacyMessage}},
	}
	mockClient := &fakegithub.FakeClient{IssueComments: existingComments}
	verifier := &Verifier{ghClient: mockClient}
	extPR := pr{org: "testOrg", repo: "testRepo", prNum: 1}

	// commentOnPR should detect the legacy comment and not post a duplicate
	err, created := verifier.commentOnPR(extPR, newMessage)
	if err != nil {
		t.Errorf("Unexpected error: %v", err)
	}
	if !created {
		t.Errorf("Expected created=true (comment already exists), but got false")
	}
	// Verify no new comment was posted
	if len(mockClient.IssueComments[1]) != 1 {
		t.Errorf("Expected 1 comment (no duplicate), but got %d", len(mockClient.IssueComments[1]))
	}
}

func TestGetPRS(t *testing.T) {
	issue := jira.Issue{ID: "OCPBUGS-0000"}
	removeLinkArray := []jira.RemoteLink{
		{
			ID:           1234,
			Self:         "https://issues.redhat.com/rest/api/2/issue/OCPBUGSM-0000/remotelink/0000",
			GlobalID:     "EXTBZ-14641175-Red Hat Errata Tool-0000",
			Application:  nil,
			Relationship: "external trackers",
			Object: &jira.RemoteLinkObject{
				URL:   "https://errata.devel.redhat.com/advisory/0000",
				Title: "Red Hat Errata Tool 95802",
			},
		},
		{
			ID:           1234,
			Self:         "https://issues.redhat.com/rest/api/2/issue/OCPBUGSM-0000/remotelink/1234",
			GlobalID:     "EXTBZ-14641175-Github-openshift/kube-state-metrics/pull/000",
			Application:  nil,
			Relationship: "external trackers",
			Object: &jira.RemoteLinkObject{
				URL:   "https://github.com/openshift/kube-state-metrics/pull/000",
				Title: "Red Hat Errata Tool 95802",
			},
		},
	}
	remoteLinks := make(map[string][]jira.RemoteLink)
	remoteLinks["OCPBUGS-0000"] = removeLinkArray

	c := &fakejira.FakeClient{Issues: []*jira.Issue{&issue}, RemovedLinks: removeLinkArray, ExistingLinks: remoteLinks}

	extLinks, errs := getPRs([]string{"OCPBUGS-0000"}, c)

	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %s", errs)
	}

	for key, value := range extLinks {
		if key != "OCPBUGS-0000" {
			t.Fatalf("unexpected key for external links: %s", key)
		}
		if len(value) != 1 {
			t.Fatalf("unexpected number of external links: %v", extLinks)
		}
		if !reflect.DeepEqual(value[0], pr{org: "openshift", repo: "kube-state-metrics", prNum: 0}) {
			t.Fatalf("unexpected value for the external links. Expecting: %v but got: %v", pr{org: "openshift", repo: "kube-state-metrics", prNum: 0}, value[0])
		}
	}
}

func TestGetPRsSkipsUpstreamOrganizations(t *testing.T) {
	issue := jira.Issue{ID: "OCPBUGS-126131"}
	remoteLinks := map[string][]jira.RemoteLink{
		"OCPBUGS-126131": {
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/grpc/grpc-go/pull/9365"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/route-controller-manager/pull/116"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift-eng/ci-tools/pull/55"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/osac-project/ocp-service-accounts/pull/1"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/red-hat-storage/ocs-operator/pull/2"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift-kni/sriov-dp-admission-controller/pull/3"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/quay/quay/pull/4"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/OpenShift/cluster-kube-controller-manager-operator/pull/5"}},
		},
	}
	jiraClient := &fakejira.FakeClient{
		Issues:        []*jira.Issue{&issue},
		ExistingLinks: remoteLinks,
	}

	jiraPRs, errs := getPRs([]string{"OCPBUGS-126131"}, jiraClient)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %s", errs)
	}
	expected := map[string][]pr{
		"OCPBUGS-126131": {
			{org: "openshift", repo: "route-controller-manager", prNum: 116},
			{org: "openshift-eng", repo: "ci-tools", prNum: 55},
			{org: "osac-project", repo: "ocp-service-accounts", prNum: 1},
			{org: "red-hat-storage", repo: "ocs-operator", prNum: 2},
			{org: "openshift-kni", repo: "sriov-dp-admission-controller", prNum: 3},
			{org: "quay", repo: "quay", prNum: 4},
			{org: "OpenShift", repo: "cluster-kube-controller-manager-operator", prNum: 5},
		},
	}
	if !reflect.DeepEqual(jiraPRs, expected) {
		t.Fatalf("unexpected PRs: expected %v, got %v", expected, jiraPRs)
	}

	remoteLinks["OCPBUGS-126131"] = []jira.RemoteLink{
		{Object: &jira.RemoteLinkObject{URL: "https://github.com/grpc/grpc-go/pull/9365"}},
	}
	jiraPRs, errs = getPRs([]string{"OCPBUGS-126131"}, jiraClient)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors for upstream-only links: %s", errs)
	}
	if len(jiraPRs) != 0 {
		t.Fatalf("expected no PRs for upstream-only links, got %v", jiraPRs)
	}
}

func TestIssueTargetReleaseCheck(t *testing.T) {
	issueJSON := "{\n \"id\":\"0000\",\n\"key\":\"OCPBUGS-0000\",\n\"fields\":{\n \"customfield_10855\": [\n{\n\"name\": \"4.11.Z\"\n}\n]\n}\n}"

	var issue jira.Issue
	err := json.Unmarshal([]byte(issueJSON), &issue)
	if err != nil {
		t.Fatalf("failed to unmarshall test issue")
	}
	testCases := []struct {
		name       string
		tagRelease string
		expected   bool
	}{
		{
			name:       "Valid Tag",
			tagRelease: "4.11",
			expected:   false,
		},
		{
			name:       "Invalid tag",
			tagRelease: "4.12",
			expected:   true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			check, err := issueTargetReleaseCheck(&issue, tc.tagRelease, "test")
			if err != nil {
				t.Fatalf("unexpected errors: %s", err)
			}
			if check != tc.expected {
				t.Errorf("expected  %t but got %t for tagVersion: %v", tc.expected, check, tc.tagRelease)
			}
		})
	}
}

func readJSONIntoObject(issueJSON string, issue *jira.Issue) error {
	if err := json.Unmarshal([]byte(issueJSON), &issue); err != nil {
		return fmt.Errorf("failed to unmarshall the json to a struct")
	}
	return nil
}

func TestVerifyIssues(t *testing.T) {
	// since the VerifyIssues command may modify issues, make a separate copy for each test
	var onQAIssue jira.Issue
	var onQAIssue2 jira.Issue
	var onQAIssue3 jira.Issue
	var onQAIssue4 jira.Issue
	var onQAIssue5 jira.Issue
	var onQAIssue6 jira.Issue
	var modifiedIssue1 jira.Issue
	var modifiedIssue2 jira.Issue
	var verifiedIssue jira.Issue
	var verifiedAndCommentedIssue jira.Issue
	var inProgressIssue jira.Issue
	var inProgressIssue2 jira.Issue

	issuesToUnmarshall := []struct {
		issueJSON string
		object    *jira.Issue
	}{
		{
			issueJSON: onQAIssueJSON,
			object:    &onQAIssue,
		},
		{
			issueJSON: onQAIssueJSON,
			object:    &onQAIssue2,
		},
		{
			issueJSON: onQAIssueJSON,
			object:    &onQAIssue3,
		},
		{
			issueJSON: onQAIssueJSON,
			object:    &onQAIssue4,
		},
		{
			issueJSON: onQAIssueJSON,
			object:    &onQAIssue5,
		},
		{
			issueJSON: onQAIssueJSON,
			object:    &onQAIssue6,
		},
		{
			issueJSON: verifiedIssueJSON,
			object:    &verifiedIssue,
		},
		{
			issueJSON: verifiedAndCommentedIssueJSON,
			object:    &verifiedAndCommentedIssue,
		},
		{
			issueJSON: inProgressIssueJSON,
			object:    &inProgressIssue,
		},
		{
			issueJSON: inProgressIssueJSON,
			object:    &inProgressIssue2,
		},
		{
			issueJSON: modifiedIssueJSON,
			object:    &modifiedIssue1,
		},
		{
			issueJSON: modifiedIssueJSON,
			object:    &modifiedIssue2,
		},
	}

	for _, issue := range issuesToUnmarshall {
		if err := readJSONIntoObject(issue.issueJSON, issue.object); err != nil {
			t.Fatal(err.Error())
		}
	}

	var remoteLink []jira.RemoteLink

	err := json.Unmarshal([]byte(remoteLinksJSON), &remoteLink)
	if err != nil {
		t.Fatalf("Failed to unmarshall remoteLinksJSON")
	}

	jiraTransition := []jira.Transition{
		{
			Name: "Verified",
			ID:   "123",
			To:   jira.Status{Name: "Verified", Description: "The issues has been verified"},
		},
		{
			Name: "ON_QA",
			ID:   "456",
			To:   jira.Status{Name: "ON_QA", Description: "Status ON_QA"},
		},
	}

	existingLinks := make(map[string][]jira.RemoteLink)
	existingLinks["OCPBUGS-123"] = remoteLink

	testCases := []struct {
		name                 string
		jiraFakeClientData   jiraFakeClientData
		gitHubFakeClientData gitHubFakeClientData
		issueToVerify        string
		tagName              string
		expected             expectedResult
		labelsError          error
	}{
		{
			name: "Missing QE-Approved label",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&onQAIssue},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{},
			issueToVerify:        "OCPBUGS-123",
			tagName:              "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "",
				message:                          "Fix included in release 4.10\nJira issue will not be automatically moved to VERIFIED for the following reasons:\n- PR openshift/vmware-vsphere-csi-driver-operator#105 not approved by the QA Contact\n\nThis issue must now be manually moved to VERIFIED by Jack Smith",
				expectPostMergeVerificationLabel: true,
			},
		},
		{
			name: "Move ON_QA to Verified",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&onQAIssue2},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{issueLabelsExisting: []string{"openshift/vmware-vsphere-csi-driver-operator#105:qe-approved"}},
			issueToVerify:        "OCPBUGS-123",
			tagName:              "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "Verified",
				message:                          "Fix included in release 4.10\nAll linked GitHub PRs have been approved by a QA contact; updating bug status to VERIFIED",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Already verified Issue",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&verifiedIssue},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
			},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "Verified",
				message:                          "Fix included in release 4.10",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Already verified and Commented Issue",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&verifiedAndCommentedIssue},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
			},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.13.0-0.nightly-2022-11-12",
			expected: expectedResult{
				errors:                           nil,
				status:                           "Verified",
				message:                          "Fix included in release 4.13.0-0.nightly-2022-11-12",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Issue in the wrong state",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&inProgressIssue},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
			},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "In Progress",
				message:                          "",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Wrong TagName",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&inProgressIssue2},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{},
			issueToVerify:        "OCPBUGS-123",
			tagName:              "4.12",
			expected: expectedResult{
				errors:                           nil,
				status:                           "In Progress",
				message:                          "",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Fail to get PR",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&onQAIssue3},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           []error{errors.New("internal Error on Automation")},
				status:                           "ON_QA",
				message:                          "",
				expectPostMergeVerificationLabel: false,
			},
			labelsError: errors.New("injected error"),
		},
		{
			name: "Move qe-approved and pre-merge verified to verified",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&onQAIssue4},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{issueLabelsExisting: []string{
				"openshift/vmware-vsphere-csi-driver-operator#105:qe-approved",
				"openshift/vmware-vsphere-csi-driver-operator#105:verified",
			}},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "Verified",
				message:                          "Fix included in release 4.10\nAll linked GitHub PRs have been approved by a QA contact; updating bug status to VERIFIED",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Move MODIFIED pre-merge verified issue to verified",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&modifiedIssue1},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{issueLabelsExisting: []string{
				"openshift/vmware-vsphere-csi-driver-operator#105:verified",
			}},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "Verified",
				message:                          "Fix included in release 4.10\nAll linked GitHub PRs have been approved by a QA contact; updating bug status to VERIFIED",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Move ON_QA pre-merge verified to verified",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&onQAIssue5},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{issueLabelsExisting: []string{"openshift/vmware-vsphere-csi-driver-operator#105:verified"}},
			issueToVerify:        "OCPBUGS-123",
			tagName:              "4.10",
			expected: expectedResult{
				errors:                           nil,
				status:                           "Verified",
				message:                          "Fix included in release 4.10\nAll linked GitHub PRs have been approved by a QA contact; updating bug status to VERIFIED",
				expectPostMergeVerificationLabel: false,
			},
		},
		{
			name: "Move MODIFIED pre-merge verified-later to ON_QA",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&modifiedIssue2},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{issueLabelsExisting: []string{
				"openshift/vmware-vsphere-csi-driver-operator#105:verified",
				"openshift/vmware-vsphere-csi-driver-operator#105:verified-later",
			}},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           []error{},
				status:                           "ON_QA",
				message:                          "Fix included in release 4.10\nJira issue will not be automatically moved to VERIFIED for the following reasons:\n- PR openshift/vmware-vsphere-csi-driver-operator#105 not approved by the QA Contact\n\nThis issue must now be manually moved to VERIFIED by Jack Smith",
				expectPostMergeVerificationLabel: true,
			},
		},
		{
			name: "Dont move ON_QA pre-merge verified-later to verified",
			jiraFakeClientData: jiraFakeClientData{
				issues:        []*jira.Issue{&onQAIssue6},
				remoteLinks:   remoteLink,
				existingLinks: existingLinks,
				transitions:   jiraTransition,
			},
			gitHubFakeClientData: gitHubFakeClientData{issueLabelsExisting: []string{
				"openshift/vmware-vsphere-csi-driver-operator#105:verified",
				"openshift/vmware-vsphere-csi-driver-operator#105:verified-later",
			}},
			issueToVerify: "OCPBUGS-123",
			tagName:       "4.10",
			expected: expectedResult{
				errors:                           []error{},
				status:                           "ON_QA",
				message:                          "Fix included in release 4.10\nJira issue will not be automatically moved to VERIFIED for the following reasons:\n- PR openshift/vmware-vsphere-csi-driver-operator#105 not approved by the QA Contact\n\nThis issue must now be manually moved to VERIFIED by Jack Smith",
				expectPostMergeVerificationLabel: true,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			jc := &fakejira.FakeClient{
				Issues:        tc.jiraFakeClientData.issues,
				RemovedLinks:  tc.jiraFakeClientData.remoteLinks,
				ExistingLinks: tc.jiraFakeClientData.existingLinks,
				Transitions:   tc.jiraFakeClientData.transitions,
			}
			// Initialize IssueComments
			ghCommentMap := make(map[int][]github.IssueComment, 0)
			upstreamFakeGH := &fakegithub.FakeClient{IssueLabelsExisting: tc.gitHubFakeClientData.issueLabelsExisting, IssueComments: ghCommentMap}
			gh := &fakeGHClient{GetIssueLabelsError: tc.labelsError, FakeClient: upstreamFakeGH}
			v := NewVerifier(jc, gh, &plugins.Configuration{})
			err := v.VerifyIssues([]string{tc.issueToVerify}, tc.tagName)
			if len(err) != len(tc.expected.errors) {
				t.Fatalf("number of errors (%d) does not match expected number of errors (%d)", len(err), len(tc.expected.errors))
			}
			for index, actualError := range err {
				if index > len(tc.expected.errors)+1 {
					break
				}
				if actualError.Error() != tc.expected.errors[index].Error() {
					t.Errorf("Actual error (%s) does not match expected error (%s)", actualError.Error(), tc.expected.errors[index].Error())
				}
			}
			if tc.expected.status != "" {
				if jc.Issues[0].Fields.Status.Name != tc.expected.status {
					t.Errorf("Unexpected issues status. Expecting: %s, but got: %s", tc.expected.status, jc.Issues[0].Fields.Status.Name)
				}
			}
			if tc.expected.message != "" {
				foundExpectedComment := false
				for _, comment := range jc.Issues[0].Fields.Comments.Comments {
					if comment.Body == tc.expected.message {
						foundExpectedComment = true
						break
					}
				}
				if !foundExpectedComment {
					t.Errorf("The issue is not commented as expected!")
				}
			} else {
				if len(jc.Issues[0].Fields.Comments.Comments) > 0 {
					t.Errorf("A comment was made when none were expected")
				}
			}

			// Verify post-merge-verification label expectation
			hasPostMergeLabel := slices.Contains(jc.Issues[0].Fields.Labels, "post-merge-verification")
			if tc.expected.expectPostMergeVerificationLabel && !hasPostMergeLabel {
				t.Errorf("Expected 'post-merge-verification' label to be present, but it was not found in labels: %v", jc.Issues[0].Fields.Labels)
			}
			if !tc.expected.expectPostMergeVerificationLabel && hasPostMergeLabel {
				t.Errorf("Expected 'post-merge-verification' label to be absent, but it was found in labels: %v", jc.Issues[0].Fields.Labels)
			}
		})
	}
}

// TestDetermineFixVersion tests the determineFixVersion method.
func TestDetermineFixVersion(t *testing.T) {
	testCases := []struct {
		name            string
		projectVersions map[string][]*jira.Version
		feature         *jira.Issue
		version         string
		expected        string
	}{
		{
			name:            "NilProjectVersions",
			projectVersions: nil,
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name:            "NilProjectVersionsWithDotZeroVersion",
			projectVersions: nil,
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name:            "NoProjectVersions",
			projectVersions: map[string][]*jira.Version{},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name:            "NoProjectVersionsWithDotZeroVersion",
			projectVersions: map[string][]*jira.Version{},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "NoMatchingProject",
			projectVersions: map[string][]*jira.Version{
				"PROJECT2": {
					{
						Name: "X.Y.z",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name: "NoMatchingProjectWithDotZeroVersion",
			projectVersions: map[string][]*jira.Version{
				"PROJECT2": {
					{
						Name: "X.Y.z",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "MatchingProjectWithMatchingVersion",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "X.Y.z",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name: "MatchingProjectWithMatchingDotZeroVersion",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "X.Y.0",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "MatchingProjectWithMatchingVersionWithPrefix",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-X.Y.z",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "openshift-X.Y.z",
		},
		{
			name: "MatchingProjectWithMatchingDotZeroVersionWithPrefix",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-X.Y.0",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "openshift-X.Y.0",
		},
		{
			name: "MatchingProjectWithNonMatchingVersion",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "A.B.c",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name: "MatchingProjectWithNonMatchingDotZeroVersion",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "A.B.c",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "MatchingProjectWithNonMatchingVersionWithPrefix",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-A.B.c",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name: "MatchingProjectWithNonMatchingDotZeroVersionWithPrefix",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-A.B.c",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "MultipleMatchingVersions1",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "X.Y.z",
					},
					{
						Name: "openshift-X.Y.z",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name: "MultipleMatchingVersions2",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-X.Y.z",
					},
					{
						Name: "X.Y.z",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.z",
			expected: "X.Y.z",
		},
		{
			name: "MultipleMatchingDotZeroVersions1",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "X.Y.0",
					},
					{
						Name: "openshift-X.Y.0",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "MultipleMatchingDotZeroVersions2",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-X.Y.0",
					},
					{
						Name: "X.Y.0",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y.0",
		},
		{
			name: "MajorMinorRelease",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-X.Y",
					},
					{
						Name: "X.Y",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "X.Y",
		},
		{
			name: "MajorMinorReleaseWithPrefix",
			projectVersions: map[string][]*jira.Version{
				"PROJECT1": {
					{
						Name: "openshift-X.Y",
					},
				},
			},
			feature: &jira.Issue{
				Fields: &jira.IssueFields{
					Project: jira.Project{
						Key: "PROJECT1",
					},
				},
			},
			version:  "X.Y.0",
			expected: "openshift-X.Y",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			mockClient := &fakejira.FakeClient{
				ProjectVersions: tc.projectVersions,
			}
			verifier := NewVerifier(mockClient, &fakeGHClient{}, &plugins.Configuration{})
			fixVersion, err := verifier.determineFixVersion(tc.feature, tc.version)
			if err != nil {
				t.Errorf("Unexpected error: %v", err)
			}
			if fixVersion != tc.expected {
				t.Errorf("expected: %s, but got: %s", tc.expected, fixVersion)
			}
		})
	}
}

const (
	onQAIssueJSON = `
{
  "key": "OCPBUGS-123",
  "fields": {
    "status": {
      "description": "Status ON_QA",
      "name": "ON_QA"
    },
    "customfield_10470": {
      "name": "qa_contact@redhat.com",
      "key": "qa_contact",
      "emailAddress": "qa_contact@redhat.com",
      "displayName": "Jack Smith"
    },
    "customfield_10855": [
      {
        "self": "https://issues.redhat.com/rest/api/2/version/12390168",
        "id": "12390168",
        "description": "Release Version",
        "name": "4.10.z"
      }
    ],
    "comment": {
      "comments": []
    }
  }
}
`

	verifiedIssueJSON = `
{
  "key": "OCPBUGS-123",
  "fields": {
    "status": {
      "description": "Issue is verified",
      "name": "Verified"
    },
    "customfield_10470": {
      "name": "qa_contact@redhat.com",
      "key": "qa_contact",
      "emailAddress": "qa_contact@redhat.com",
      "displayName": "Jack Smith"
    },
    "customfield_10855": [
      {
        "self": "https://issues.redhat.com/rest/api/2/version/12390168",
        "id": "12390168",
        "description": "Release Version",
        "name": "4.10.z"
      }
    ],
    "comment": {
      "comments": []
    }
  }
}
`

	verifiedAndCommentedIssueJSON = `
{
  "key": "OCPBUGS-123",
  "fields": {
    "status": {
      "description": "Issue is verified",
      "name": "Verified"
    },
    "customfield_10470": {
      "name": "qa_contact@redhat.com",
      "key": "qa_contact",
      "emailAddress": "qa_contact@redhat.com",
      "displayName": "Jack Smith"
    },
    "customfield_10855": [
      {
        "self": "https://issues.redhat.com/rest/api/2/version/12390168",
        "id": "12390168",
        "description": "Release Version",
        "name": "4.13.0"
      }
    ],
    "comment": {
      "comments": [
		{
			"author": {
				"self": "https://issues.redhat.com/rest/api/2/user?username=openshift-crt-jira-release-controller",
				"name": "openshift-crt-jira-release-controller",
				"key": "JIRAUSER189509",
				"emailAddress": "brawilli+openshift-crt-jira-release-controller@redhat.com",

				"displayName": "OpenShift Release-Controller Bot",
				"active": true,
				"timeZone": "America/New_York"
			},
			"body": "Fix included in release 4.13.0-0.nightly-2022-11-12",
			"updateAuthor": {
				"self": "https://issues.redhat.com/rest/api/2/user?username=openshift-crt-jira-release-controller",
				"name": "openshift-crt-jira-release-controller",
				"key": "JIRAUSER189509",
				"emailAddress": "brawilli+openshift-crt-jira-release-controller@redhat.com",
				"displayName": "OpenShift Release-Controller Bot",
				"active": true,
				"timeZone": "America/New_York"
			},
			"created": "2022-11-12T20:56:58.911+0000",
			"updated": "2022-11-12T20:56:58.911+0000",
			"visibility": {
				"type": "group",
				"value": "Red Hat Employee"
			}
		}
    ]
    }
  }
}
`

	inProgressIssueJSON = `
{
  "key": "OCPBUGS-123",
  "fields": {
    "status": {
      "description": "Issue is in progress",
      "name": "In Progress"
    },
    "customfield_10470": {
      "name": "qa_contact@redhat.com",
      "key": "qa_contact",
      "emailAddress": "qa_contact@redhat.com",
      "displayName": "Jack Smith"
    },
    "customfield_10855": [
      {
        "self": "https://issues.redhat.com/rest/api/2/version/12390168",
        "id": "12390168",
        "description": "Release Version",
        "name": "4.10.z"
      }
    ],
    "comment": {
      "comments": []
    }
  }
}
`

	modifiedIssueJSON = `
{
  "key": "OCPBUGS-123",
  "fields": {
    "status": {
      "description": "Status MODIFIED",
      "name": "MODIFIED"
    },
    "customfield_10470": {
      "name": "qa_contact@redhat.com",
      "key": "qa_contact",
      "emailAddress": "qa_contact@redhat.com",
      "displayName": "Jack Smith"
    },
    "customfield_10855": [
      {
        "self": "https://issues.redhat.com/rest/api/2/version/12390168",
        "id": "12390168",
        "description": "Release Version",
        "name": "4.10.z"
      }
    ],
    "comment": {
      "comments": []
    }
  }
}
`

	remoteLinksJSON = `
[
  {
    "object": {
      "url": "https://github.com/openshift/vmware-vsphere-csi-driver-operator/pull/105"
    }
  }
]
`
)

func TestRefreshChildPRs(t *testing.T) {
	blocksLink := func(childKey string) *jira.IssueLink {
		return &jira.IssueLink{
			Type:         jira.IssueLinkType{Name: "Blocks", Inward: "is blocked by", Outward: "blocks"},
			OutwardIssue: &jira.Issue{Key: childKey},
		}
	}
	dependLink := func(childKey string) *jira.IssueLink {
		return &jira.IssueLink{
			Type:        jira.IssueLinkType{Name: "Depend", Inward: "is depended on by", Outward: "depends on"},
			InwardIssue: &jira.Issue{Key: childKey},
		}
	}
	childRemoteLink := func(url string) jira.RemoteLink {
		return jira.RemoteLink{Object: &jira.RemoteLinkObject{URL: url}}
	}
	openPR := func(num int) *github.PullRequest {
		return &github.PullRequest{Number: num, State: github.PullRequestStateOpen}
	}
	closedPR := func(num int) *github.PullRequest {
		return &github.PullRequest{Number: num, State: github.PullRequestStateClosed}
	}
	mergedPR := func(num int) *github.PullRequest {
		return &github.PullRequest{Number: num, State: github.PullRequestStateClosed, Merged: true}
	}

	testCases := []struct {
		name           string
		parentIssue    *jira.Issue
		childIssues    []*jira.Issue
		childLinks     map[string][]jira.RemoteLink
		ghLabels       []string
		prs            map[int]*github.PullRequest
		expectComments map[int][]string
	}{
		{
			name: "Blocks child PR with jira/invalid-bug gets /jira refresh",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/42")},
			},
			ghLabels: []string{
				"openshift/installer#42:jira/invalid-bug",
				"OpenShift/Installer#42:jira/invalid-bug",
			},
			prs:            map[int]*github.PullRequest{42: openPR(42)},
			expectComments: map[int][]string{42: {"/jira refresh"}},
		},
		{
			name: "Depend child PR with jira/invalid-bug gets /jira refresh",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{dependLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/42")},
			},
			ghLabels:       []string{"openshift/installer#42:jira/invalid-bug"},
			prs:            map[int]*github.PullRequest{42: openPR(42)},
			expectComments: map[int][]string{42: {"/jira refresh"}},
		},
		{
			name: "No children: parent with no issue links",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{}},
			},
			expectComments: map[int][]string{},
		},
		{
			name: "Child PR without jira/invalid-bug label: no comment posted",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/42")},
			},
			ghLabels:       []string{"openshift/installer#42:approved"},
			prs:            map[int]*github.PullRequest{42: openPR(42)},
			expectComments: map[int][]string{},
		},
		{
			name: "Child PR in wrong org: skipped",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/kubernetes/kubernetes/pull/99")},
			},
			ghLabels:       []string{"kubernetes/kubernetes#99:jira/invalid-bug"},
			expectComments: map[int][]string{},
		},
		{
			name: "Child PR in openshift-eng org: processed",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift-eng/ci-tools/pull/55")},
			},
			ghLabels:       []string{"openshift-eng/ci-tools#55:jira/invalid-bug"},
			prs:            map[int]*github.PullRequest{55: openPR(55)},
			expectComments: map[int][]string{55: {"/jira refresh"}},
		},
		{
			name: "Multiple children with mixed link types: all get refreshed",
			parentIssue: &jira.Issue{
				Key: "OCPBUGS-100",
				Fields: &jira.IssueFields{
					IssueLinks: []*jira.IssueLink{
						blocksLink("OCPBUGS-200"),
						dependLink("OCPBUGS-300"),
					},
				},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}, {Key: "OCPBUGS-300"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/10")},
				"OCPBUGS-300": {
					childRemoteLink("https://github.com/openshift/machine-config-operator/pull/20"),
					childRemoteLink("https://github.com/openshift-eng/ci-tools/pull/30"),
				},
			},
			ghLabels: []string{
				"openshift/installer#10:jira/invalid-bug",
				"openshift/machine-config-operator#20:jira/invalid-bug",
				"openshift-eng/ci-tools#30:jira/invalid-bug",
			},
			prs: map[int]*github.PullRequest{
				10: openPR(10),
				20: openPR(20),
				30: openPR(30),
			},
			expectComments: map[int][]string{
				10: {"/jira refresh"},
				20: {"/jira refresh"},
				30: {"/jira refresh"},
			},
		},
		{
			name: "Unrecognized link type ignored",
			parentIssue: &jira.Issue{
				Key: "OCPBUGS-100",
				Fields: &jira.IssueFields{
					IssueLinks: []*jira.IssueLink{
						{
							Type:         jira.IssueLinkType{Name: "Related"},
							OutwardIssue: &jira.Issue{Key: "OCPBUGS-50"},
						},
						blocksLink("OCPBUGS-200"),
					},
				},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-50"}, {Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-50":  {childRemoteLink("https://github.com/openshift/installer/pull/1")},
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/3")},
			},
			ghLabels: []string{
				"openshift/installer#1:jira/invalid-bug",
				"openshift/installer#3:jira/invalid-bug",
			},
			prs:            map[int]*github.PullRequest{3: openPR(3)},
			expectComments: map[int][]string{3: {"/jira refresh"}},
		},
		{
			name: "Error handling: missing child issue doesn't crash",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-MISSING")}},
			},
			childIssues:    []*jira.Issue{},
			expectComments: map[int][]string{},
		},
		{
			name: "Closed child PR with jira/invalid-bug is skipped",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/42")},
			},
			ghLabels:       []string{"openshift/installer#42:jira/invalid-bug"},
			prs:            map[int]*github.PullRequest{42: closedPR(42)},
			expectComments: map[int][]string{},
		},
		{
			name: "Merged child PR with jira/invalid-bug is skipped",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{blocksLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {childRemoteLink("https://github.com/openshift/installer/pull/42")},
			},
			ghLabels:       []string{"openshift/installer#42:jira/invalid-bug"},
			prs:            map[int]*github.PullRequest{42: mergedPR(42)},
			expectComments: map[int][]string{},
		},
		{
			name: "Duplicate remote links: different URL formats for the same PR only gets one /jira refresh",
			parentIssue: &jira.Issue{
				Key:    "OCPBUGS-100",
				Fields: &jira.IssueFields{IssueLinks: []*jira.IssueLink{dependLink("OCPBUGS-200")}},
			},
			childIssues: []*jira.Issue{{Key: "OCPBUGS-200"}},
			childLinks: map[string][]jira.RemoteLink{
				"OCPBUGS-200": {
					childRemoteLink("https://github.com/openshift/installer/pull/42"),
					childRemoteLink("https://github.com/openshift/installer/pull/42/files"),
					childRemoteLink("https://github.com/OpenShift/Installer/pull/42"),
				},
			},
			ghLabels:       []string{"openshift/installer#42:jira/invalid-bug"},
			prs:            map[int]*github.PullRequest{42: openPR(42)},
			expectComments: map[int][]string{42: {"/jira refresh"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			issues := []*jira.Issue{tc.parentIssue}
			issues = append(issues, tc.childIssues...)

			existingLinks := make(map[string][]jira.RemoteLink)
			maps.Copy(existingLinks, tc.childLinks)

			jc := &fakejira.FakeClient{
				Issues:        issues,
				ExistingLinks: existingLinks,
			}
			upstreamGH := &fakegithub.FakeClient{
				IssueLabelsExisting: tc.ghLabels,
				IssueComments:       make(map[int][]github.IssueComment),
				PullRequests:        tc.prs,
			}
			gh := &fakeGHClient{FakeClient: upstreamGH}

			v := NewVerifier(jc, gh, &plugins.Configuration{})
			v.refreshChildPRs(tc.parentIssue)

			for prNum, expectedBodies := range tc.expectComments {
				actualComments := upstreamGH.IssueComments[prNum]
				if len(actualComments) != len(expectedBodies) {
					t.Errorf("PR #%d: expected %d comments, got %d", prNum, len(expectedBodies), len(actualComments))
					continue
				}
				for i, body := range expectedBodies {
					if actualComments[i].Body != body {
						t.Errorf("PR #%d comment %d: expected %q, got %q", prNum, i, body, actualComments[i].Body)
					}
				}
			}
			for prNum, comments := range upstreamGH.IssueComments {
				if _, expected := tc.expectComments[prNum]; !expected && len(comments) > 0 {
					t.Errorf("PR #%d: unexpected %d comment(s) posted", prNum, len(comments))
				}
			}
		})
	}
}

func TestRefreshChildPRsRetriesCaseVariantAfterTransientFailure(t *testing.T) {
	parentIssue := &jira.Issue{
		Key: "OCPBUGS-100",
		Fields: &jira.IssueFields{
			IssueLinks: []*jira.IssueLink{{
				Type:         jira.IssueLinkType{Name: "Blocks"},
				OutwardIssue: &jira.Issue{Key: "OCPBUGS-200"},
			}},
		},
	}
	childLinks := map[string][]jira.RemoteLink{
		"OCPBUGS-200": {
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/installer/pull/42"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/OpenShift/Installer/pull/42"}},
		},
	}
	jiraClient := &fakejira.FakeClient{
		Issues:        []*jira.Issue{parentIssue, {Key: "OCPBUGS-200"}},
		ExistingLinks: childLinks,
	}
	upstreamGH := &fakegithub.FakeClient{
		IssueLabelsExisting: []string{"OpenShift/Installer#42:jira/invalid-bug"},
		IssueComments:       make(map[int][]github.IssueComment),
		PullRequests:        map[int]*github.PullRequest{42: {Number: 42, State: github.PullRequestStateOpen}},
	}
	gh := &fakeGHClient{
		GetPullRequestError:  errors.New("transient GitHub read failure"),
		GetPullRequestErrors: 1,
		FakeClient:           upstreamGH,
	}

	NewVerifier(jiraClient, gh, &plugins.Configuration{}).refreshChildPRs(parentIssue)

	if len(upstreamGH.IssueComments[42]) != 1 {
		t.Fatalf("expected case-variant link to be retried and receive one comment, got %d", len(upstreamGH.IssueComments[42]))
	}
}

func TestRefreshChildPRsRetriesCaseVariantAfterCommentFailure(t *testing.T) {
	parentIssue := &jira.Issue{
		Key: "OCPBUGS-100",
		Fields: &jira.IssueFields{
			IssueLinks: []*jira.IssueLink{{
				Type:         jira.IssueLinkType{Name: "Blocks"},
				OutwardIssue: &jira.Issue{Key: "OCPBUGS-200"},
			}},
		},
	}
	childLinks := map[string][]jira.RemoteLink{
		"OCPBUGS-200": {
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/OpenShift/Installer/pull/42"}},
			{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/installer/pull/42"}},
		},
	}
	jiraClient := &fakejira.FakeClient{
		Issues:        []*jira.Issue{parentIssue, {Key: "OCPBUGS-200"}},
		ExistingLinks: childLinks,
	}
	upstreamGH := &fakegithub.FakeClient{
		IssueLabelsExisting: []string{
			"OpenShift/Installer#42:jira/invalid-bug",
			"openshift/installer#42:jira/invalid-bug",
		},
		IssueComments: make(map[int][]github.IssueComment),
		PullRequests:  map[int]*github.PullRequest{42: {Number: 42, State: github.PullRequestStateOpen}},
	}
	gh := &fakeGHClient{
		CreateCommentError:  errors.New("transient GitHub write failure"),
		CreateCommentErrors: 1,
		FakeClient:          upstreamGH,
	}

	NewVerifier(jiraClient, gh, &plugins.Configuration{}).refreshChildPRs(parentIssue)

	if len(upstreamGH.IssueComments[42]) != 1 {
		t.Fatalf("expected case-variant link to be retried and receive one comment, got %d", len(upstreamGH.IssueComments[42]))
	}
}

func TestSumMapValues(t *testing.T) {
	var testCases = []struct {
		name   string
		m      map[string]int
		expect int
	}{
		{
			name:   "NilMap",
			m:      nil,
			expect: 0,
		},
		{
			name:   "EmptyMap",
			m:      map[string]int{},
			expect: 0,
		},
		{
			name: "SingleEntryZero",
			m: map[string]int{
				"node-1": 0,
			},
			expect: 0,
		},
		{
			name: "SingleEntryNonZero",
			m: map[string]int{
				"node-1": 2,
			},
			expect: 2,
		},
		{
			name: "MultipleEntriesZero",
			m: map[string]int{
				"node-1": 0,
				"node-2": 0,
			},
			expect: 0,
		},
		{
			name: "MultipleEntriesNonZero",
			m: map[string]int{
				"node-1": 1,
				"node-2": 2,
			},
			expect: 3,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := sumMapValues(tc.m)
			if got != tc.expect {
				t.Errorf("expected: %d, but got: %d", tc.expect, got)
			}
		})
	}
}

func TestSimpleBackoff(t *testing.T) {
	retryWaitMin := 1 * time.Second
	retryWaitMax := 30 * time.Second
	for i := range 10 {
		t.Run(fmt.Sprintf("Attempt-%d", i), func(t *testing.T) {
			got := simpleBackOff(retryWaitMin, retryWaitMax, i)
			expect := min(time.Duration(math.Pow(2, float64(i))*float64(retryWaitMin)), retryWaitMax)
			if got != expect {
				t.Errorf("expect: %s, but got: %s", expect, got)
			}
		})
	}
}

func TestJiraBackoff(t *testing.T) {
	var testCases = []struct {
		name         string
		data         map[string]int
		retryWaitMin time.Duration
		retryWaitMax time.Duration
		attempt      int
		response     *http.Response
		expect       time.Duration
	}{
		{
			name:         "NilData",
			data:         nil,
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response:     &http.Response{StatusCode: 200},
			expect:       1 * time.Second,
		},
		{
			name:         "NilResponse",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response:     nil,
			expect:       1 * time.Second,
		},
		{
			name:         "200Response",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response:     &http.Response{StatusCode: 200},
			expect:       1 * time.Second,
		},
		{
			name:         "429ResponseMissingHeaders",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response:     &http.Response{StatusCode: 429},
			expect:       1 * time.Second,
		},
		{
			name:         "429ResponseMissingNodeIdHeader",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response: &http.Response{
				Header:     http.Header{},
				StatusCode: 429,
			},
			expect: 1 * time.Second,
		},
		{
			name:         "429ResponseMissingIntervalHeader",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
				},
				StatusCode: 429,
			},
			expect: 1 * time.Second,
		},
		{
			name:         "429ResponseMissingFillRateHeader",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
				},
				StatusCode: 429,
			},
			expect: 1 * time.Second,
		},
		{
			name:         "429ResponseMissingRetryAfterHeader",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
					"X-Ratelimit-Fillrate": []string{
						"15",
					},
				},
				StatusCode: 429,
			},
			expect: 1 * time.Second,
		},
		{
			name:         "429ResponseWithRateLimitHeadersRetryAfter",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
					"X-Ratelimit-Fillrate": []string{
						"15",
					},
					"Retry-After": []string{
						"2",
					},
				},
				StatusCode: 429,
			},
			expect: 1 * time.Second,
		},
		{
			name:         "429ResponseWithRateLimitHeadersRetryAfterFirstAttempt",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      1,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
					"X-Ratelimit-Fillrate": []string{
						"15",
					},
					"Retry-After": []string{
						"2",
					},
				},
				StatusCode: 429,
			},
			expect: 2 * time.Second,
		},
		{
			name:         "429ResponseWithRateLimitHeadersRetryAfterSecondAttempt",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      2,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
					"X-Ratelimit-Fillrate": []string{
						"15",
					},
					"Retry-After": []string{
						"2",
					},
				},
				StatusCode: 429,
			},
			expect: 4 * time.Second,
		},
		{
			name:         "429ResponseWithRateLimitHeadersRetryAfterThirdAttempt",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      3,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
					"X-Ratelimit-Fillrate": []string{
						"15",
					},
					"Retry-After": []string{
						"2",
					},
				},
				StatusCode: 429,
			},
			expect: 8 * time.Second,
		},
		{
			name:         "429ResponseWithRateLimitHeaders",
			data:         map[string]int{},
			retryWaitMin: 1 * time.Second,
			retryWaitMax: 30 * time.Second,
			attempt:      0,
			response: &http.Response{
				Header: http.Header{
					"X-Anodeid": []string{
						"node-1",
					},
					"X-Ratelimit-Interval-Seconds": []string{
						"60",
					},
					"X-Ratelimit-Fillrate": []string{
						"15",
					},
					"Retry-After": []string{
						"0",
					},
				},
				StatusCode: 429,
			},
			// This value is equal to X-Ratelimit-Interval-Seconds / X-Ratelimit-Fillrate
			expect: 4 * time.Second,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rateLimitInfo := &RateLimitInfo{Data: tc.data}

			got := rateLimitInfo.JiraBackoff(tc.retryWaitMin, tc.retryWaitMax, tc.attempt, tc.response)
			if got != tc.expect {
				t.Errorf("expected: %d, but got: %d", tc.expect, got)
			}
		})
	}
}

func TestSetFeatureFixedVersions(t *testing.T) {
	testCases := []struct {
		name                 string
		jiraFakeClientData   jiraFakeClientData
		gitHubFakeClientData gitHubFakeClientData
		issues               sets.Set[string]
		tagName              string
		version              string
		expected             expectedResult
		labelsError          error
	}{
		{
			name:                 "Unable to get Jira Issue",
			jiraFakeClientData:   jiraFakeClientData{issues: []*jira.Issue{}},
			gitHubFakeClientData: gitHubFakeClientData{},
			issues:               sets.Set[string]{"OCPBUGS-123": {}},
			tagName:              "4.11.0-0.nightly-2025-08-26-203916",
			version:              "4.11",
			expected: expectedResult{
				errors: []error{fmt.Errorf("unable to get jira ID OCPBUGS-123: No issue OCPBUGS-123 found")},
			},
		},
		{
			name: "Issue with no links sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{},
			issues:               sets.Set[string]{"OCPBUGS-123": {}},
			tagName:              "4.11.0-0.nightly-2025-08-26-203916",
			version:              "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with unmerged PR link comments only",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{
					30175: {Merged: false},
				},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message: "Feature partially included in release 4.11.0-0.nightly-2025-08-26-203916",
				status:  "POST",
			},
		},
		{
			name: "Issue with merged PR link sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{30175: {Merged: true}},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with merged and unmerged PR links only comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175"}},
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30164"}},
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30165"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{
					30175: {Merged: true},
					30164: {Merged: true},
					30165: {Merged: false},
				},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message: "Feature partially included in release 4.11.0-0.nightly-2025-08-26-203916",
				status:  "POST",
			},
		},
		{
			name: "Issue with non-github remote link sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://issues.redhat.com/browse/OCPBUGS-456"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{30175: {Merged: true}},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with incorrect PR link sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175/foo"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{30175: {Merged: true}},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with incorrect PR number sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175a"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{30175: {Merged: true}},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with incorrect PR repo sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift-eng/origin/pull/30175"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{30175: {Merged: true}},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with missing PR link sets feature version and comments",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{},
			issues:               sets.Set[string]{"OCPBUGS-123": {}},
			tagName:              "4.11.0-0.nightly-2025-08-26-203916",
			version:              "4.11",
			expected: expectedResult{
				message:    "Feature included in release 4.11.0-0.nightly-2025-08-26-203916; setting FixVersions to 4.11",
				fixVersion: "4.11",
				status:     "POST",
			},
		},
		{
			name: "Issue with FixVersion already set",
			jiraFakeClientData: jiraFakeClientData{
				issues: []*jira.Issue{
					{
						Key: "OCPBUGS-123",
						Fields: &jira.IssueFields{
							Comments: &jira.Comments{
								Comments: []*jira.Comment{},
							},
							Status: &jira.Status{
								Description: "Status POST",
								Name:        "POST",
							},
							FixVersions: []*jira.FixVersion{
								{
									Name: "4.11",
								},
							},
						},
					},
				},
				existingLinks: map[string][]jira.RemoteLink{
					"OCPBUGS-123": {
						{Object: &jira.RemoteLinkObject{URL: "https://github.com/openshift/origin/pull/30175"}},
					},
				},
			},
			gitHubFakeClientData: gitHubFakeClientData{
				pullRequests: map[int]*github.PullRequest{30175: {Merged: true}},
			},
			issues:  sets.Set[string]{"OCPBUGS-123": {}},
			tagName: "4.11.0-0.nightly-2025-08-26-203916",
			version: "4.11",
			expected: expectedResult{
				fixVersion: "4.11",
				status:     "POST",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			jc := &fakejira.FakeClient{
				Issues:        tc.jiraFakeClientData.issues,
				RemovedLinks:  tc.jiraFakeClientData.remoteLinks,
				ExistingLinks: tc.jiraFakeClientData.existingLinks,
				Transitions:   tc.jiraFakeClientData.transitions,
			}
			// Initialize IssueComments
			ghCommentMap := make(map[int][]github.IssueComment)
			upstreamFakeGH := &fakegithub.FakeClient{
				IssueLabelsExisting: tc.gitHubFakeClientData.issueLabelsExisting,
				IssueComments:       ghCommentMap,
				PullRequests:        tc.gitHubFakeClientData.pullRequests,
			}
			gh := &fakeGHClient{GetIssueLabelsError: tc.labelsError, FakeClient: upstreamFakeGH}
			v := NewVerifier(jc, gh, &plugins.Configuration{})
			errs := v.SetFeatureFixedVersions(tc.issues, tc.tagName, tc.version)

			if len(errs) != len(tc.expected.errors) {
				t.Fatalf("number of errors (%d) does not match expected number of errors (%d)", len(errs), len(tc.expected.errors))
			}
			for index, actualError := range errs {
				if index > len(tc.expected.errors)+1 {
					break
				}
				if actualError.Error() != tc.expected.errors[index].Error() {
					t.Errorf("Actual error (%s) does not match expected error (%s)", actualError.Error(), tc.expected.errors[index].Error())
				}
			}
			if len(jc.Issues) > 0 {
				if tc.expected.status != "" {
					if jc.Issues[0].Fields.Status.Name != tc.expected.status {
						t.Errorf("Unexpected issues status. Expecting: %s, but got: %s", tc.expected.status, jc.Issues[0].Fields.Status.Name)
					}
				} else {
					if jc.Issues[0].Fields.Status != nil && len(jc.Issues[0].Fields.Status.Name) > 0 {
						t.Errorf("Unexpected issues status. Expecting: %s, but got: %s", tc.expected.status, jc.Issues[0].Fields.Status.Name)
					}
				}
				if tc.expected.fixVersion != "" {
					if jc.Issues[0].Fields.FixVersions[0].Name != tc.expected.fixVersion {
						t.Errorf("Unexpected issue FixVersion. Expecting: %s, but got: %s", tc.expected.fixVersion, jc.Issues[0].Fields.FixVersions[0].Name)
					}
				} else {
					if jc.Issues[0].Fields.FixVersions != nil && jc.Issues[0].Fields.FixVersions[0] != nil && len(jc.Issues[0].Fields.FixVersions[0].Name) > 0 {
						t.Errorf("Unexpected issue FixVersion. Expecting: %s, but got: %s", tc.expected.fixVersion, jc.Issues[0].Fields.FixVersions[0].Name)
					}
				}
				if tc.expected.message != "" {
					foundExpectedComment := false
					for _, comment := range jc.Issues[0].Fields.Comments.Comments {
						if comment.Body == tc.expected.message {
							foundExpectedComment = true
							break
						}
					}
					if !foundExpectedComment {
						t.Errorf("The issue is not commented as expected!")
					}
				} else {
					if len(jc.Issues) > 0 && len(jc.Issues[0].Fields.Comments.Comments) > 0 {
						t.Errorf("A comment was made when none were expected")
					}
				}
			}
		})
	}
}
