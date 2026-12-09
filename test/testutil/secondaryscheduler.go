/*
 * +-------------------------------------------------------------------+
 * | Copyright (c) 2025, 2026 IBM Corp.                                |
 * | SPDX-License-Identifier: Apache-2.0                               |
 * +-------------------------------------------------------------------+
 */

package testutil

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	secondarySchedulerNamespace = "openshift-secondary-scheduler-operator"
	// leader election lease configured for the secondary scheduler (resourceLock: leases)
	secondarySchedulerLeaseName      = "secondary-scheduler"
	secondarySchedulerLeaseNamespace = secondarySchedulerNamespace
)

// ForcePullLatestSchedulerImage creates a Pod in "openshift-secondary-scheduler-operator" namespace to force-pull scheduler image on all of
// control-plane nodes.
// note: This function may leave puller Pods, and therefore caller must use CleanupForcePullPods() in DeferCleanup().
func ForcePullLatestSchedulerImage(ctx context.Context, k8sClientset *kubernetes.Clientset, schedImage string) {
	nodes, err := k8sClientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: "node-role.kubernetes.io/worker",
	})
	Expect(err).To(BeNil())

	for _, node := range nodes.Items {
		if !IsNodeReady(node) {
			_, err = fmt.Fprintf(GinkgoWriter, "Skip pulling secondary scheduler image on %s: NotReady\n", node.Name)
			Expect(err).To(BeNil())
			continue
		}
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
					"kubernetes.io/hostname": node.Name,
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
		g.Expect(len(pods.Items)).Should(BeNumerically(">=", len(nodes.Items)))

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

// WaitForSecondarySchedulerLeaseAcquired waits until the leader-election Lease of the secondary scheduler
// (secondarySchedulerLeaseNamespace/secondarySchedulerLeaseName) is occupied by a live scheduler Pod, i.e. the Lease has a holder,
// the holder is a running Pod in "openshift-secondary-scheduler-operator" namespace, and the Lease has been renewed within its lease duration.
// The timeout exceeds the configured leaseDuration (2m17s) + retryPeriod (26s) because a stale Lease held by a
// previous scheduler Pod must expire before a new Pod can acquire it.
func WaitForSecondarySchedulerLeaseAcquired(ctx context.Context, k8sClientset *kubernetes.Clientset) {
	leaseNamespace, leaseName := secondarySchedulerLeaseNamespace, secondarySchedulerLeaseName
	By(fmt.Sprintf("waiting for secondary scheduler to acquire lease %s/%s", leaseNamespace, leaseName))
	Eventually(func(g Gomega) {
		lease, err := k8sClientset.CoordinationV1().Leases(leaseNamespace).Get(ctx, leaseName, metav1.GetOptions{})
		g.Expect(err).To(BeNil())

		g.Expect(lease.Spec.HolderIdentity).NotTo(BeNil(), "lease has no holder")
		holder := *lease.Spec.HolderIdentity
		g.Expect(holder).NotTo(BeEmpty(), "lease has no holder")

		// the lease must be actively renewed by the holder.
		g.Expect(lease.Spec.RenewTime).NotTo(BeNil(), "lease has not been renewed")
		leaseDuration := 137 * time.Second
		if lease.Spec.LeaseDurationSeconds != nil {
			leaseDuration = time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second
		}
		g.Expect(time.Since(lease.Spec.RenewTime.Time)).Should(BeNumerically("<", leaseDuration),
			fmt.Sprintf("lease held by %s has expired (renewTime: %s)", holder, lease.Spec.RenewTime.Time))

		// the holder identity is "<hostname>_<uid>" where hostname is the Pod name of the scheduler.
		pods, err := k8sClientset.CoreV1().Pods(secondarySchedulerNamespace).List(ctx, metav1.ListOptions{})
		g.Expect(err).To(BeNil())
		holderIsRunningPod := false
		for _, pod := range pods.Items {
			if pod.Status.Phase == corev1.PodRunning && strings.HasPrefix(holder, pod.Name+"_") {
				holderIsRunningPod = true
				break
			}
		}
		g.Expect(holderIsRunningPod).To(BeTrue(),
			fmt.Sprintf("lease holder %s is not a running Pod in %s", holder, secondarySchedulerNamespace))
	}).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
}
