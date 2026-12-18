package agent

import (
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// DaemonSetCheck requires each named DaemonSet to cover the full list of nodes.
type DaemonSetCheck struct {
	Namespace string   `json:"namespace"`
	Names     []string `json:"names"`
	Nodes     []string `json:"nodes"`
}

// NodeReady can precede the return of a node's essential pods after a reboot.
// Read the pods at the gate instead of using the last health poll.
func daemonSetsReady(ctx context.Context, cs kubernetes.Interface, check DaemonSetCheck) (bool, error) {
	nodes := check.Nodes
	if len(nodes) == 0 || check.Namespace == "" || len(check.Names) == 0 {
		return false, nil
	}
	pods, err := cs.CoreV1().Pods(check.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, err
	}
	for _, name := range check.Names {
		ds, err := cs.AppsV1().DaemonSets(check.Namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		if ds.DeletionTimestamp != nil || ds.Generation == 0 || ds.Status.ObservedGeneration != ds.Generation ||
			int(ds.Status.DesiredNumberScheduled) != len(nodes) || int(ds.Status.UpdatedNumberScheduled) != len(nodes) {
			return false, nil
		}
		ready := map[string]bool{}
		want := &ds.Spec.Template.Spec
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning && podReady(p) &&
				metav1.IsControlledBy(p, ds) && sameImages(p.Spec.Containers, want.Containers) &&
				sameImages(p.Spec.InitContainers, want.InitContainers) {
				ready[p.Spec.NodeName] = true
			}
		}
		for _, node := range nodes {
			if node == "" || !ready[node] {
				return false, nil
			}
			delete(ready, node)
		}
	}
	return true, nil
}

func sameImages(got, want []corev1.Container) bool {
	return slices.EqualFunc(got, want, func(a, b corev1.Container) bool {
		return a.Name == b.Name && a.Image == b.Image
	})
}
