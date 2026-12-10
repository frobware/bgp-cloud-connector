package controller

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/openshift/bgp-cloud-connector/internal/platform"
)

// newTestMachine returns a Machine whose status names node, with the node
// UID given. A deleting Machine carries the finalizer that keeps it present
// while the Machine controller removes its instance.
func newTestMachine(name, node string, nodeUID types.UID, deleting bool) *unstructured.Unstructured {
	m := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": MachineGVK.GroupVersion().String(),
		"kind":       MachineGVK.Kind,
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "openshift-machine-api",
		},
		"status": map[string]interface{}{
			"nodeRef": map[string]interface{}{
				"kind": "Node",
				"name": node,
				"uid":  string(nodeUID),
			},
		},
	}}
	if deleting {
		now := metav1.Now()
		m.SetDeletionTimestamp(&now)
		m.SetFinalizers([]string{"machine.machine.openshift.io"})
	}
	return m
}

func newTestRouterNodeWithUID(name, ip, zone string, uid types.UID) *corev1.Node {
	node := newRouterNode(name, ip, zone, "gce://project/"+zone+"/"+name)
	node.UID = uid
	return node
}

func retiringNames(nodes []platform.RouterNode) map[string]bool {
	out := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		out[n.Name] = n.Retiring
	}
	return out
}

func TestListNodesMarksRetiringRouters(t *testing.T) {
	tests := []struct {
		name           string
		machinesServed bool
		machines       []client.Object
		listErr        error
		want           map[string]bool
	}{
		{
			name:           "a router whose Machine is deleting is retiring",
			machinesServed: true,
			machines: []client.Object{
				newTestMachine("machine-a", "node-a", "uid-a", true),
				newTestMachine("machine-b", "node-b", "uid-b", false),
			},
			want: map[string]bool{"node-a": true, "node-b": false},
		},
		{
			name:           "a deleting Machine that names an earlier node of the same name is ignored",
			machinesServed: true,
			machines: []client.Object{
				newTestMachine("machine-a", "node-a", "uid-old", true),
			},
			want: map[string]bool{"node-a": false, "node-b": false},
		},
		{
			name:           "without the Machine API no router is retiring",
			machinesServed: false,
			machines: []client.Object{
				newTestMachine("machine-a", "node-a", "uid-a", true),
			},
			want: map[string]bool{"node-a": false, "node-b": false},
		},
		{
			name:           "a failed Machine lookup marks no router retiring",
			machinesServed: true,
			machines: []client.Object{
				newTestMachine("machine-a", "node-a", "uid-a", true),
			},
			listErr: errors.New("machines.machine.openshift.io is forbidden"),
			want:    map[string]bool{"node-a": false, "node-b": false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objects := append([]client.Object{
				newTestRouterNodeWithUID("node-a", "10.0.128.2", "us-east1-b", "uid-a"),
				newTestRouterNodeWithUID("node-b", "10.0.128.3", "us-east1-c", "uid-b"),
			}, tt.machines...)

			builder := fake.NewClientBuilder().WithScheme(configTestScheme()).WithObjects(objects...)
			if tt.listErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if u, ok := list.(*unstructured.UnstructuredList); ok && u.GroupVersionKind().Group == MachineGVK.Group {
							return tt.listErr
						}
						return c.List(ctx, list, opts...)
					},
				})
			}

			r := &BGPCloudConfigurationReconciler{Client: builder.Build(), MachinesServed: tt.machinesServed}
			config := newTestBGPCloudConfiguration()
			config.Spec.RouterNodeSelector = map[string]string{"bgp_router": "true"}

			complete, incomplete, err := r.listNodes(context.Background(), config, true)
			if err != nil {
				t.Fatalf("listNodes: %v", err)
			}
			if len(incomplete) != 0 {
				t.Fatalf("incomplete = %v, want none", incomplete)
			}

			got := retiringNames(complete)
			for name, want := range tt.want {
				if got[name] != want {
					t.Errorf("%s Retiring = %v, want %v", name, got[name], want)
				}
			}
		})
	}
}

func TestRouterInventoryHashChangesWhenARouterRetires(t *testing.T) {
	node := platform.RouterNode{
		Name:       "node-a",
		PrivateIP:  "10.0.128.2",
		Zone:       "us-east1-b",
		ProviderID: "gce://project/us-east1-b/node-a",
	}
	retiring := node
	retiring.Retiring = true

	if routerInventoryHash([]platform.RouterNode{node}, nil) == routerInventoryHash([]platform.RouterNode{retiring}, nil) {
		t.Error("inventory hash unchanged when a router retires: no cloud pass would release it")
	}
}

func TestMachineDeletionStartedPredicate(t *testing.T) {
	deleting := newTestMachine("machine-a", "node-a", "uid-a", true)
	live := newTestMachine("machine-a", "node-a", "uid-a", false)
	p := machineDeletionStartedPredicate()

	tests := []struct {
		name string
		got  bool
		want bool
	}{
		{"deletion starts", p.Update(event.UpdateEvent{ObjectOld: live, ObjectNew: deleting}), true},
		{"a live Machine changes", p.Update(event.UpdateEvent{ObjectOld: live, ObjectNew: live}), false},
		{"a deleting Machine changes", p.Update(event.UpdateEvent{ObjectOld: deleting, ObjectNew: deleting}), false},
		{"a Machine is created", p.Create(event.CreateEvent{Object: live}), false},
		{"a Machine is removed", p.Delete(event.DeleteEvent{Object: deleting}), false},
		{"a generic event", p.Generic(event.GenericEvent{Object: live}), false},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: predicate = %v, want %v", tt.name, tt.got, tt.want)
		}
	}
}

// failingMapper answers every mapping with err, as discovery does when the
// API server cannot be reached or refuses the request.
type failingMapper struct {
	meta.RESTMapper
	err error
}

func (m failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, m.err
}

func TestServesMachines(t *testing.T) {
	served := meta.NewDefaultRESTMapper(nil)
	served.Add(MachineGVK, meta.RESTScopeNamespace)
	discoveryErr := errors.New("connection refused")

	tests := []struct {
		name    string
		mapper  meta.RESTMapper
		want    bool
		wantErr error
	}{
		{name: "Machines served", mapper: served, want: true},
		{name: "Machines not served", mapper: meta.NewDefaultRESTMapper(nil), want: false},
		{name: "discovery fails", mapper: failingMapper{err: discoveryErr}, want: false, wantErr: discoveryErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ServesMachines(tt.mapper)
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Errorf("ServesMachines = %v, %v; want %v, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
