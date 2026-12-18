package agent

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDaemonSetsReady(t *testing.T) {
	nodes := []string{"a", "b", "c", "worker"}
	var objects []runtime.Object
	for _, name := range []string{"network", "helper"} {
		ds := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: metav1.NamespaceSystem, UID: types.UID(name), Generation: 2},
			Status:     appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 4, UpdatedNumberScheduled: 4},
		}
		ds.Spec.Template.Spec.Containers = []corev1.Container{{Name: name, Image: "example.invalid/" + name + ":1"}}
		objects = append(objects, ds)
		for _, node := range nodes {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-" + node, Namespace: ds.Namespace, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}},
				Spec:       *ds.Spec.Template.Spec.DeepCopy(),
				Status:     corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
			}
			pod.Spec.NodeName = node
			objects = append(objects, pod)
		}
	}
	cs := fake.NewClientset(objects...)
	check := func(want bool, targets []string) {
		t.Helper()
		ready, err := daemonSetsReady(t.Context(), cs, DaemonSetCheck{Namespace: metav1.NamespaceSystem, Names: []string{"network", "helper"}, Nodes: targets})
		if err != nil || ready != want {
			t.Fatalf("ready = %v, want %v, err = %v", ready, want, err)
		}
	}
	check(true, nodes)
	check(false, nodes[:3])
	pods := cs.CoreV1().Pods(metav1.NamespaceSystem)
	good, err := pods.Get(t.Context(), "helper-worker", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, breakPod := range []func(*corev1.Pod){
		func(p *corev1.Pod) { p.Status.Conditions = nil },
		func(p *corev1.Pod) { p.OwnerReferences[0].UID = "former" },
		func(p *corev1.Pod) { p.Spec.Containers[0].Image = "old" },
		func(p *corev1.Pod) { p.DeletionTimestamp = new(metav1.Now()) },
		func(p *corev1.Pod) { p.Spec.NodeName = "a" },
	} {
		p := good.DeepCopy()
		breakPod(p)
		if _, err := pods.Update(t.Context(), p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		check(false, nodes)
	}
	if _, err := pods.Update(t.Context(), good, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check(true, nodes)
	sets := cs.AppsV1().DaemonSets(metav1.NamespaceSystem)
	ds, err := sets.Get(t.Context(), "network", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ds.Generation++
	if _, err := sets.Update(t.Context(), ds, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check(false, nodes)
}
