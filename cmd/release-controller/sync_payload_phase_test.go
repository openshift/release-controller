package main

import (
	"context"
	"testing"
	"time"

	imagev1 "github.com/openshift/api/image/v1"
	imagefake "github.com/openshift/client-go/image/clientset/versioned/fake"
	"github.com/openshift/release-controller/pkg/apis/release/v1alpha1"
	payloadfake "github.com/openshift/release-controller/pkg/client/clientset/versioned/fake"
	payloadinformers "github.com/openshift/release-controller/pkg/client/informers/externalversions"
	payloadlisters "github.com/openshift/release-controller/pkg/client/listers/release/v1alpha1"
	releasecontroller "github.com/openshift/release-controller/pkg/release-controller"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
)

func TestPayloadPhaseConditionChanged(t *testing.T) {
	tests := []struct {
		name string
		old  *v1alpha1.ReleasePayload
		new  *v1alpha1.ReleasePayload
		want bool
	}{
		{
			name: "accepted status changes",
			old:  payloadWithCondition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionUnknown),
			new:  payloadWithCondition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
			want: true,
		},
		{
			name: "rejected status changes",
			old:  payloadWithCondition(v1alpha1.ConditionPayloadRejected, metav1.ConditionFalse),
			new:  payloadWithCondition(v1alpha1.ConditionPayloadRejected, metav1.ConditionTrue),
			want: true,
		},
		{
			name: "failed status changes",
			old:  payloadWithCondition(v1alpha1.ConditionPayloadFailed, metav1.ConditionFalse),
			new:  payloadWithCondition(v1alpha1.ConditionPayloadFailed, metav1.ConditionTrue),
			want: true,
		},
		{
			name: "other condition changes are ignored",
			old:  payloadWithCondition(v1alpha1.ConditionPayloadCreated, metav1.ConditionFalse),
			new:  payloadWithCondition(v1alpha1.ConditionPayloadCreated, metav1.ConditionTrue),
			want: false,
		},
		{
			name: "condition details change without status change is ignored",
			old:  payloadWithCondition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
			new: &v1alpha1.ReleasePayload{
				Status: v1alpha1.ReleasePayloadStatus{
					Conditions: []metav1.Condition{{
						Type:    v1alpha1.ConditionPayloadAccepted,
						Status:  metav1.ConditionTrue,
						Reason:  "NewReason",
						Message: "new message",
					}},
				},
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := payloadPhaseConditionChanged(test.old, test.new); got != test.want {
				t.Errorf("expected %t, got %t", test.want, got)
			}
		})
	}
}

func TestSyncPayloadPhase(t *testing.T) {
	tests := []struct {
		name         string
		condition    metav1.Condition
		initialPhase string
		wantPhase    string
	}{
		{
			name:         "accepted payload updates phase annotation",
			condition:    condition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
			initialPhase: releasecontroller.ReleasePhaseReady,
			wantPhase:    releasecontroller.ReleasePhaseAccepted,
		},
		{
			name:         "rejected payload updates phase annotation",
			condition:    condition(v1alpha1.ConditionPayloadRejected, metav1.ConditionTrue),
			initialPhase: releasecontroller.ReleasePhaseReady,
			wantPhase:    releasecontroller.ReleasePhaseRejected,
		},
		{
			name:         "failed payload updates phase annotation",
			condition:    condition(v1alpha1.ConditionPayloadFailed, metav1.ConditionTrue),
			initialPhase: releasecontroller.ReleasePhaseReady,
			wantPhase:    releasecontroller.ReleasePhaseFailed,
		},
		{
			name:         "matching phase is unchanged",
			condition:    condition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
			initialPhase: releasecontroller.ReleasePhaseAccepted,
			wantPhase:    releasecontroller.ReleasePhaseAccepted,
		},
		{
			name:         "non-terminal condition is ignored",
			condition:    condition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionUnknown),
			initialPhase: releasecontroller.ReleasePhaseReady,
			wantPhase:    releasecontroller.ReleasePhaseReady,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := &v1alpha1.ReleasePayload{
				ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
				Spec: v1alpha1.ReleasePayloadSpec{
					PayloadCoordinates: v1alpha1.PayloadCoordinates{
						Namespace:          "ocp",
						ImagestreamName:    "release",
						ImagestreamTagName: "4.13.0",
					},
				},
				Status: v1alpha1.ReleasePayloadStatus{
					ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
						Status: v1alpha1.ReleaseCreationJobSuccess,
					},
					Conditions: []metav1.Condition{test.condition},
				},
			}
			imageClient := imagefake.NewSimpleClientset(imageStreamWithTag("ocp", "release", "4.13.0", map[string]string{
				releasecontroller.ReleaseAnnotationPhase: test.initialPhase,
			}))
			payloadClient := payloadfake.NewSimpleClientset(payload)
			payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, time.Second)
			payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

			controller := &Controller{
				imageClient: imageClient.ImageV1(),
				releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
					Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{
						"ocp": payloadInformer.Lister().ReleasePayloads("ocp"),
					},
				},
			}

			stopCh := make(chan struct{})
			defer close(stopCh)
			payloadInformerFactory.Start(stopCh)
			if !cache.WaitForNamedCacheSync(test.name, stopCh, payloadInformer.Informer().HasSynced) {
				t.Fatal("failed to wait for payload cache sync")
			}

			if err := controller.syncPayloadPhase("ocp/4.13.0"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			updated, err := imageClient.ImageV1().ImageStreams("ocp").Get(context.TODO(), "release", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("unexpected error getting image stream: %v", err)
			}
			updatedTag := releasecontroller.FindTagReference(updated, "4.13.0")
			if updatedTag == nil {
				t.Fatal("expected image stream tag to exist")
			}
			if got := updatedTag.Annotations[releasecontroller.ReleaseAnnotationPhase]; got != test.wantPhase {
				t.Errorf("expected phase %q, got %q", test.wantPhase, got)
			}
		})
	}
}

func TestAddReleasePayloadNamespaceReconcilesExistingTerminalPayloads(t *testing.T) {
	payload := &v1alpha1.ReleasePayload{
		ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
		Status: v1alpha1.ReleasePayloadStatus{
			ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
				Status: v1alpha1.ReleaseCreationJobSuccess,
			},
			Conditions: []metav1.Condition{
				condition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
			},
		},
	}
	payloadClient := payloadfake.NewSimpleClientset(payload)
	payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, 0)
	payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

	controller := &Controller{
		releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
			Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{},
		},
		payloadPhaseQueue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[string](),
			workqueue.TypedRateLimitingQueueConfig[string]{Name: "payloadPhase"},
		),
	}
	controller.AddReleasePayloadNamespace("ocp", payloadInformer)

	stopCh := make(chan struct{})
	defer close(stopCh)
	payloadInformerFactory.Start(stopCh)
	if !cache.WaitForNamedCacheSync("payload phase", stopCh, payloadInformer.Informer().HasSynced) {
		t.Fatal("failed to wait for payload cache sync")
	}

	if err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, time.Second, true, func(ctx context.Context) (bool, error) {
		return controller.payloadPhaseQueue.Len() == 1, nil
	}); err != nil {
		t.Fatalf("expected one payload to be queued: %v", err)
	}
}

func TestSyncPayloadPhaseHonorsLimitSources(t *testing.T) {
	tests := []struct {
		name      string
		source    string
		wantPhase string
	}{
		{
			name:      "allowed source updates phase",
			source:    "ocp/allowed",
			wantPhase: releasecontroller.ReleasePhaseAccepted,
		},
		{
			name:      "excluded source is ignored",
			source:    "ocp/excluded",
			wantPhase: releasecontroller.ReleasePhaseReady,
		},
		{
			name:      "missing source is ignored",
			wantPhase: releasecontroller.ReleasePhaseReady,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			payload := &v1alpha1.ReleasePayload{
				ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
				Spec: v1alpha1.ReleasePayloadSpec{
					PayloadCoordinates: v1alpha1.PayloadCoordinates{
						Namespace:          "ocp",
						ImagestreamName:    "release",
						ImagestreamTagName: "4.13.0",
					},
				},
				Status: v1alpha1.ReleasePayloadStatus{
					ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
						Status: v1alpha1.ReleaseCreationJobSuccess,
					},
					Conditions: []metav1.Condition{
						condition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
					},
				},
			}
			annotations := map[string]string{
				releasecontroller.ReleaseAnnotationPhase: releasecontroller.ReleasePhaseReady,
			}
			if test.source != "" {
				annotations[releasecontroller.ReleaseAnnotationSource] = test.source
			}
			imageClient := imagefake.NewSimpleClientset(imageStreamWithTag("ocp", "release", "4.13.0", annotations))
			payloadClient := payloadfake.NewSimpleClientset(payload)
			payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, time.Second)
			payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

			controller := &Controller{
				imageClient: imageClient.ImageV1(),
				releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
					Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{
						"ocp": payloadInformer.Lister().ReleasePayloads("ocp"),
					},
				},
				onlySources: sets.New("allowed"),
			}

			stopCh := make(chan struct{})
			defer close(stopCh)
			payloadInformerFactory.Start(stopCh)
			if !cache.WaitForNamedCacheSync(test.name, stopCh, payloadInformer.Informer().HasSynced) {
				t.Fatal("failed to wait for payload cache sync")
			}

			if err := controller.syncPayloadPhase("ocp/4.13.0"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			updated, err := imageClient.ImageV1().ImageStreams("ocp").Get(context.TODO(), "release", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("unexpected error getting image stream: %v", err)
			}
			updatedTag := releasecontroller.FindTagReference(updated, "4.13.0")
			if updatedTag == nil {
				t.Fatal("expected image stream tag to exist")
			}
			if got := updatedTag.Annotations[releasecontroller.ReleaseAnnotationPhase]; got != test.wantPhase {
				t.Errorf("expected phase %q, got %q", test.wantPhase, got)
			}
		})
	}
}

func TestSyncPayloadPhaseUsesTerminalConditionWhenCreationFailed(t *testing.T) {
	payload := &v1alpha1.ReleasePayload{
		ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
		Spec: v1alpha1.ReleasePayloadSpec{
			PayloadCoordinates: v1alpha1.PayloadCoordinates{
				Namespace:          "ocp",
				ImagestreamName:    "release",
				ImagestreamTagName: "4.13.0",
			},
		},
		Status: v1alpha1.ReleasePayloadStatus{
			ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
				Status: v1alpha1.ReleaseCreationJobFailed,
			},
			Conditions: []metav1.Condition{
				condition(v1alpha1.ConditionPayloadFailed, metav1.ConditionTrue),
			},
		},
	}
	imageClient := imagefake.NewSimpleClientset(imageStreamWithTag("ocp", "release", "4.13.0", map[string]string{
		releasecontroller.ReleaseAnnotationPhase: releasecontroller.ReleasePhaseReady,
	}))
	payloadClient := payloadfake.NewSimpleClientset(payload)
	payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, 0)
	payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

	controller := &Controller{
		imageClient: imageClient.ImageV1(),
		releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
			Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{
				"ocp": payloadInformer.Lister().ReleasePayloads("ocp"),
			},
		},
	}

	stopCh := make(chan struct{})
	defer close(stopCh)
	payloadInformerFactory.Start(stopCh)
	if !cache.WaitForNamedCacheSync("failed payload", stopCh, payloadInformer.Informer().HasSynced) {
		t.Fatal("failed to wait for payload cache sync")
	}

	if err := controller.syncPayloadPhase("ocp/4.13.0"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated, err := imageClient.ImageV1().ImageStreams("ocp").Get(context.TODO(), "release", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting image stream: %v", err)
	}
	tag := releasecontroller.FindTagReference(updated, "4.13.0")
	if tag == nil {
		t.Fatal("expected image stream tag to exist")
	}
	if got := tag.Annotations[releasecontroller.ReleaseAnnotationPhase]; got != releasecontroller.ReleasePhaseFailed {
		t.Errorf("expected phase %q, got %q", releasecontroller.ReleasePhaseFailed, got)
	}
}

func TestSyncPayloadPhaseUpdateReplacesDiagnostics(t *testing.T) {
	payload := &v1alpha1.ReleasePayload{
		ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
		Spec: v1alpha1.ReleasePayloadSpec{
			PayloadCoordinates: v1alpha1.PayloadCoordinates{
				Namespace:          "ocp",
				ImagestreamName:    "release",
				ImagestreamTagName: "4.13.0",
			},
		},
		Status: v1alpha1.ReleasePayloadStatus{
			ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
				Status: v1alpha1.ReleaseCreationJobSuccess,
			},
			Conditions: []metav1.Condition{{
				Type:    v1alpha1.ConditionPayloadRejected,
				Status:  metav1.ConditionTrue,
				Reason:  "BlockingJobFailed",
				Message: "release verification step failed",
			}},
		},
	}
	imageClient := imagefake.NewSimpleClientset(imageStreamWithTag("ocp", "release", "4.13.0", map[string]string{
		releasecontroller.ReleaseAnnotationPhase: releasecontroller.ReleasePhaseReady,
	}))
	payloadClient := payloadfake.NewSimpleClientset(payload)
	payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, 0)
	payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

	controller := &Controller{
		imageClient: imageClient.ImageV1(),
		releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
			Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{
				"ocp": payloadInformer.Lister().ReleasePayloads("ocp"),
			},
		},
	}

	stopCh := make(chan struct{})
	defer close(stopCh)
	payloadInformerFactory.Start(stopCh)
	if !cache.WaitForNamedCacheSync("rejected payload diagnostics", stopCh, payloadInformer.Informer().HasSynced) {
		t.Fatal("failed to wait for payload cache sync")
	}

	if err := controller.syncPayloadPhase("ocp/4.13.0"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated, err := imageClient.ImageV1().ImageStreams("ocp").Get(context.TODO(), "release", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting image stream: %v", err)
	}
	tag := releasecontroller.FindTagReference(updated, "4.13.0")
	if tag == nil {
		t.Fatal("expected image stream tag to exist")
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationPhase] != releasecontroller.ReleasePhaseRejected {
		t.Errorf("expected phase %q, got %q", releasecontroller.ReleasePhaseRejected, tag.Annotations[releasecontroller.ReleaseAnnotationPhase])
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationReason] != payloadPhaseSyncReason {
		t.Errorf("unexpected phase sync reason: %q", tag.Annotations[releasecontroller.ReleaseAnnotationReason])
	}
	if _, ok := tag.Annotations[releasecontroller.ReleaseAnnotationMessage]; ok {
		t.Error("expected phase sync message to be removed")
	}
}

func TestSyncPayloadPhasePreservesDiagnosticsWhenPhaseMatches(t *testing.T) {
	payload := &v1alpha1.ReleasePayload{
		ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
		Spec: v1alpha1.ReleasePayloadSpec{
			PayloadCoordinates: v1alpha1.PayloadCoordinates{
				Namespace:          "ocp",
				ImagestreamName:    "release",
				ImagestreamTagName: "4.13.0",
			},
		},
		Status: v1alpha1.ReleasePayloadStatus{
			ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
				Status: v1alpha1.ReleaseCreationJobSuccess,
			},
			Conditions: []metav1.Condition{{
				Type:    v1alpha1.ConditionPayloadAccepted,
				Status:  metav1.ConditionTrue,
				Reason:  "ReleasePayloadManuallyAccepted",
				Message: "release was manually accepted",
			}},
		},
	}
	imageClient := imagefake.NewSimpleClientset(imageStreamWithTag("ocp", "release", "4.13.0", map[string]string{
		releasecontroller.ReleaseAnnotationPhase:   releasecontroller.ReleasePhaseAccepted,
		releasecontroller.ReleaseAnnotationReason:  "OldReason",
		releasecontroller.ReleaseAnnotationMessage: "old message",
	}))
	payloadClient := payloadfake.NewSimpleClientset(payload)
	payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, 0)
	payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

	controller := &Controller{
		imageClient: imageClient.ImageV1(),
		releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
			Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{
				"ocp": payloadInformer.Lister().ReleasePayloads("ocp"),
			},
		},
	}

	stopCh := make(chan struct{})
	defer close(stopCh)
	payloadInformerFactory.Start(stopCh)
	if !cache.WaitForNamedCacheSync("accepted payload diagnostics", stopCh, payloadInformer.Informer().HasSynced) {
		t.Fatal("failed to wait for payload cache sync")
	}

	if err := controller.syncPayloadPhase("ocp/4.13.0"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated, err := imageClient.ImageV1().ImageStreams("ocp").Get(context.TODO(), "release", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting image stream: %v", err)
	}
	tag := releasecontroller.FindTagReference(updated, "4.13.0")
	if tag == nil {
		t.Fatal("expected image stream tag to exist")
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationPhase] != releasecontroller.ReleasePhaseAccepted {
		t.Errorf("expected phase %q, got %q", releasecontroller.ReleasePhaseAccepted, tag.Annotations[releasecontroller.ReleaseAnnotationPhase])
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationReason] != "OldReason" {
		t.Errorf("unexpected existing reason: %q", tag.Annotations[releasecontroller.ReleaseAnnotationReason])
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationMessage] != "old message" {
		t.Errorf("unexpected existing message: %q", tag.Annotations[releasecontroller.ReleaseAnnotationMessage])
	}
}

func TestSyncPayloadPhaseClearsDiagnosticsOnPhaseUpdate(t *testing.T) {
	payload := &v1alpha1.ReleasePayload{
		ObjectMeta: metav1.ObjectMeta{Name: "4.13.0", Namespace: "ocp"},
		Spec: v1alpha1.ReleasePayloadSpec{
			PayloadCoordinates: v1alpha1.PayloadCoordinates{
				Namespace:          "ocp",
				ImagestreamName:    "release",
				ImagestreamTagName: "4.13.0",
			},
		},
		Status: v1alpha1.ReleasePayloadStatus{
			ReleaseCreationJobResult: v1alpha1.ReleaseCreationJobResult{
				Status: v1alpha1.ReleaseCreationJobSuccess,
			},
			Conditions: []metav1.Condition{
				condition(v1alpha1.ConditionPayloadAccepted, metav1.ConditionTrue),
			},
		},
	}
	imageClient := imagefake.NewSimpleClientset(imageStreamWithTag("ocp", "release", "4.13.0", map[string]string{
		releasecontroller.ReleaseAnnotationPhase:   releasecontroller.ReleasePhaseReady,
		releasecontroller.ReleaseAnnotationReason:  "OldReason",
		releasecontroller.ReleaseAnnotationMessage: "old message",
	}))
	payloadClient := payloadfake.NewSimpleClientset(payload)
	payloadInformerFactory := payloadinformers.NewSharedInformerFactory(payloadClient, 0)
	payloadInformer := payloadInformerFactory.Release().V1alpha1().ReleasePayloads()

	controller := &Controller{
		imageClient: imageClient.ImageV1(),
		releasePayloadLister: &releasecontroller.MultiReleasePayloadLister{
			Listers: map[string]payloadlisters.ReleasePayloadNamespaceLister{
				"ocp": payloadInformer.Lister().ReleasePayloads("ocp"),
			},
		},
	}

	stopCh := make(chan struct{})
	defer close(stopCh)
	payloadInformerFactory.Start(stopCh)
	if !cache.WaitForNamedCacheSync("accepted payload stale diagnostics", stopCh, payloadInformer.Informer().HasSynced) {
		t.Fatal("failed to wait for payload cache sync")
	}

	if err := controller.syncPayloadPhase("ocp/4.13.0"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	updated, err := imageClient.ImageV1().ImageStreams("ocp").Get(context.TODO(), "release", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting image stream: %v", err)
	}
	tag := releasecontroller.FindTagReference(updated, "4.13.0")
	if tag == nil {
		t.Fatal("expected image stream tag to exist")
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationReason] != payloadPhaseSyncReason {
		t.Errorf("unexpected phase sync reason: %q", tag.Annotations[releasecontroller.ReleaseAnnotationReason])
	}
	if _, ok := tag.Annotations[releasecontroller.ReleaseAnnotationMessage]; ok {
		t.Error("expected stale rejection message to be removed")
	}
}

func payloadWithCondition(conditionType string, status metav1.ConditionStatus) *v1alpha1.ReleasePayload {
	return &v1alpha1.ReleasePayload{
		Status: v1alpha1.ReleasePayloadStatus{
			Conditions: []metav1.Condition{condition(conditionType, status)},
		},
	}
}

func condition(conditionType string, status metav1.ConditionStatus) metav1.Condition {
	return metav1.Condition{Type: conditionType, Status: status}
}

func imageStreamWithTag(namespace, streamName, tagName string, annotations map[string]string) *imagev1.ImageStream {
	return &imagev1.ImageStream{
		ObjectMeta: metav1.ObjectMeta{Name: streamName, Namespace: namespace},
		Spec: imagev1.ImageStreamSpec{
			Tags: []imagev1.TagReference{{
				Name:        tagName,
				Annotations: annotations,
			}},
		},
	}
}
