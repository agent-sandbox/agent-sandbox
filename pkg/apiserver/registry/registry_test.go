package registry

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodNotReady(t *testing.T) {
	created := time.Date(2026, 12, 3, 2, 40, 0, 0, time.UTC)
	flipped := created.Add(time.Hour)
	pod := func(st corev1.PodStatus) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(created)}, Status: st}
	}
	for _, c := range []struct {
		name   string
		st     corev1.PodStatus
		reason string
		since  time.Time
	}{
		{"unschedulable", corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: "max node group size reached"}}},
			"Unschedulable", created},
		{"image pull", corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{
			{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}}}},
			"ImagePullBackOff", created},
		{"readiness", corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: "ContainersNotReady", LastTransitionTime: metav1.NewTime(flipped)}},
			ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
			"ContainersNotReady", flipped},
		{"phase only", corev1.PodStatus{Phase: corev1.PodPending}, "Pending", created},
	} {
		got, since := podNotReady(pod(c.st))
		if got.Reason != c.reason || !since.Equal(c.since) {
			t.Errorf("%s: %+v since %v", c.name, got, since)
		}
	}
}
