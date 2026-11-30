package main

import (
	"context"
	"fmt"

	releasepayloadv1alpha1 "github.com/openshift/release-controller/pkg/apis/release/v1alpha1"
	releasecontroller "github.com/openshift/release-controller/pkg/release-controller"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog"
)

func payloadPhaseConditionChanged(oldPayload, currentPayload *releasepayloadv1alpha1.ReleasePayload) bool {
	for _, conditionType := range []string{
		releasepayloadv1alpha1.ConditionPayloadAccepted,
		releasepayloadv1alpha1.ConditionPayloadRejected,
	} {
		if payloadPhaseConditionChangedFor(oldPayload, currentPayload, conditionType) {
			return true
		}
	}
	return false
}

func payloadPhaseConditionChangedFor(oldPayload, currentPayload *releasepayloadv1alpha1.ReleasePayload, conditionType string) bool {
	oldCondition, oldFound := payloadCondition(oldPayload, conditionType)
	currentCondition, currentFound := payloadCondition(currentPayload, conditionType)
	if oldCondition.Status != currentCondition.Status || oldFound != currentFound {
		return true
	}
	return currentCondition.Status == metav1.ConditionTrue &&
		(oldCondition.Reason != currentCondition.Reason || oldCondition.Message != currentCondition.Message)
}

func payloadCondition(payload *releasepayloadv1alpha1.ReleasePayload, conditionType string) (metav1.Condition, bool) {
	for _, condition := range payload.Status.Conditions {
		if condition.Type == conditionType {
			return condition, true
		}
	}
	return metav1.Condition{}, false
}

func (c *Controller) syncPayloadPhase(key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}

	payload, err := c.releasePayloadLister.ReleasePayloads(namespace).Get(name)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}

	phase := payloadPhase(payload)
	if phase == "" {
		return nil
	}

	coordinates := payload.Spec.PayloadCoordinates
	if coordinates.Namespace == "" || coordinates.ImagestreamName == "" || coordinates.ImagestreamTagName == "" {
		return fmt.Errorf("release payload %s/%s has incomplete payload coordinates", namespace, name)
	}

	imageStream, err := c.imageClient.ImageStreams(coordinates.Namespace).Get(context.TODO(), coordinates.ImagestreamName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	imageStream = imageStream.DeepCopy()
	tag := releasecontroller.FindTagReference(imageStream, coordinates.ImagestreamTagName)
	if tag == nil {
		return nil
	}
	if c.onlySources.Len() > 0 {
		source, ok := queueKeyFor(tag.Annotations[releasecontroller.ReleaseAnnotationSource])
		if !ok || !c.onlySources.Has(source.name) {
			return nil
		}
	}
	if tag.Annotations[releasecontroller.ReleaseAnnotationPhase] == phase {
		reason, message := payloadPhaseDiagnostics(payload, phase)
		if tag.Annotations[releasecontroller.ReleaseAnnotationReason] == reason &&
			tag.Annotations[releasecontroller.ReleaseAnnotationMessage] == message {
			return nil
		}
	}

	if tag.Annotations == nil {
		tag.Annotations = map[string]string{}
	}
	tag.Annotations[releasecontroller.ReleaseAnnotationPhase] = phase
	reason, message := payloadPhaseDiagnostics(payload, phase)
	setTagAnnotation(tag.Annotations, releasecontroller.ReleaseAnnotationReason, reason)
	setTagAnnotation(tag.Annotations, releasecontroller.ReleaseAnnotationMessage, message)

	klog.V(2).Infof("Marking release payload %s/%s %s on image stream tag %s/%s:%s", namespace, name, phase, coordinates.Namespace, coordinates.ImagestreamName, coordinates.ImagestreamTagName)
	_, err = c.imageClient.ImageStreams(coordinates.Namespace).Update(context.TODO(), imageStream, metav1.UpdateOptions{})
	if errors.IsNotFound(err) {
		return nil
	}
	return err
}

func payloadPhaseDiagnostics(payload *releasepayloadv1alpha1.ReleasePayload, phase string) (string, string) {
	var conditionType string
	switch phase {
	case releasecontroller.ReleasePhaseAccepted:
		conditionType = releasepayloadv1alpha1.ConditionPayloadAccepted
	case releasecontroller.ReleasePhaseRejected:
		conditionType = releasepayloadv1alpha1.ConditionPayloadRejected
	default:
		return "", ""
	}
	for _, condition := range payload.Status.Conditions {
		if condition.Type == conditionType && condition.Status == metav1.ConditionTrue {
			return condition.Reason, condition.Message
		}
	}
	return "", ""
}

func setTagAnnotation(annotations map[string]string, key, value string) {
	if value != "" {
		annotations[key] = value
		return
	}
	delete(annotations, key)
}

func payloadPhase(payload *releasepayloadv1alpha1.ReleasePayload) string {
	if payload.Status.ReleaseCreationJobResult.Status != releasepayloadv1alpha1.ReleaseCreationJobSuccess {
		return ""
	}
	if condition, found := payloadCondition(payload, releasepayloadv1alpha1.ConditionPayloadFailed); found && condition.Status == metav1.ConditionTrue {
		return ""
	}
	for _, condition := range payload.Status.Conditions {
		switch condition.Type {
		case releasepayloadv1alpha1.ConditionPayloadAccepted:
			if condition.Status == metav1.ConditionTrue {
				return releasecontroller.ReleasePhaseAccepted
			}
		case releasepayloadv1alpha1.ConditionPayloadRejected:
			if condition.Status == metav1.ConditionTrue {
				return releasecontroller.ReleasePhaseRejected
			}
		}
	}
	return ""
}
