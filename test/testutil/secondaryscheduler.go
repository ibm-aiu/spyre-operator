/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2025, 2026 IBM Corp.                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package testutil

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ForcePullLatestSchedulerImage creates a Pod in "openshift-secondary-scheduler-operator" namespace to force-pull scheduler image on all of
// control-plane nodes.
// note: This function may leave puller Pods, and therefore caller must use CleanupForcePullPods() in DeferCleanup().
func ForcePullLatestSchedulerImage(ctx context.Context, k8sClientset *kubernetes.Clientset, schedImage string, nodeNames []string) {
	for _, nodeName := range nodeNames {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "force-sched-image-puller-",
				Namespace:    "openshift-secondary-scheduler-operator",
				Labels: map[string]string{
					"app": schedForcePullPodLabel,
				},
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:            "sched",
						Image:           schedImage,
						ImagePullPolicy: corev1.PullAlways,
						Command:         []string{"/bin/echo", "hello"},
					},
				},
				NodeSelector: map[string]string{
					"kubernetes.io/hostname": nodeName,
				},
				RestartPolicy: corev1.RestartPolicyNever,
			},
		}
		_, err := k8sClientset.CoreV1().Pods("openshift-secondary-scheduler-operator").Create(ctx, pod, metav1.CreateOptions{})
		Expect(err).To(BeNil())
	}
	DeferCleanup(CleanupForcePullPods, ctx, k8sClientset)

	Eventually(func(g Gomega) {
		pods, err := k8sClientset.CoreV1().Pods("openshift-secondary-scheduler-operator").List(ctx, metav1.ListOptions{
			LabelSelector: "app=" + schedForcePullPodLabel,
		})

		g.Expect(err).To(BeNil())
		// not equal but grater than - because old Pod may remain.
		g.Expect(len(pods.Items)).Should(BeNumerically(">=", len(nodeNames)))

		for _, pod := range pods.Items {
			message := getPodMessage(pod)
			g.Expect(pod.Status.Phase).Should(Equal(corev1.PodSucceeded), message)
		}
	}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}

func CleanupForcePullPods(ctx context.Context, k8sClientset *kubernetes.Clientset) {
	By("Cleaning up image-puller pods")
	Eventually(func(g Gomega) {
		pods, err := k8sClientset.CoreV1().Pods("openshift-secondary-scheduler-operator").List(ctx, metav1.ListOptions{
			LabelSelector: "app=" + schedForcePullPodLabel,
		})
		g.Expect(err).To(BeNil())

		for _, pod := range pods.Items {
			err = k8sClientset.CoreV1().Pods("openshift-secondary-scheduler-operator").Delete(ctx, pod.Name, metav1.DeleteOptions{})
			g.Expect(err).To(BeNil())
		}
		pods, err = k8sClientset.CoreV1().Pods("openshift-secondary-scheduler-operator").List(ctx, metav1.ListOptions{
			LabelSelector: "app=" + schedForcePullPodLabel,
		})
		g.Expect(err).To(BeNil())
		g.Expect(len(pods.Items)).Should(Equal(0))
	}).WithTimeout(60 * time.Second).WithPolling(5 * time.Second).Should(Succeed())
}
