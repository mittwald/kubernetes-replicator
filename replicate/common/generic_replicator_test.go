package common

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

func newTestGenericReplicator() *GenericReplicator {
	repl := &GenericReplicator{
		ReplicatorConfig: ReplicatorConfig{Kind: "ConfigMap"},
		Store:            cache.NewStore(cache.MetaNamespaceKeyFunc),
		DependencyMap:    make(map[string]map[string]interface{}),
		DependentMap:     make(map[string]string),
	}
	repl.UpdateFuncs = UpdateFuncs{
		ReplicateDataFrom: func(source interface{}, target interface{}) error {
			sourceConfigMap := source.(*corev1.ConfigMap)
			targetConfigMap := target.(*corev1.ConfigMap)
			targetConfigMap.Data = make(map[string]string, len(sourceConfigMap.Data))
			for key, value := range sourceConfigMap.Data {
				targetConfigMap.Data[key] = value
			}
			return nil
		},
		PatchDeleteDependent: func(_ string, target interface{}) (interface{}, error) {
			return target, nil
		},
	}
	return repl
}

func testConfigMap(namespace, name, value, source string) *corev1.ConfigMap {
	annotations := make(map[string]string)
	if source != "" {
		annotations[ReplicateFromAnnotation] = source
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: annotations},
		Data:       map[string]string{"value": value},
	}
}

func storeTestObject(t *testing.T, store cache.Store, obj interface{}) {
	t.Helper()
	_, exists, err := store.GetByKey(MustGetKey(obj))
	require.NoError(t, err)
	if exists {
		require.NoError(t, store.Update(obj))
	} else {
		require.NoError(t, store.Add(obj))
	}
}

func TestGenericReplicatorRebindingDetachesOldSourceAndPreservesSiblings(t *testing.T) {
	repl := newTestGenericReplicator()
	sourceA := testConfigMap("source-a", "config", "A", "")
	sourceB := testConfigMap("source-b", "config", "B", "")
	target := testConfigMap("target", "config", "", "source-a/config")
	sibling := testConfigMap("target", "sibling", "", "source-a/config")
	for _, obj := range []interface{}{sourceA, sourceB, target, sibling} {
		storeTestObject(t, repl.Store, obj)
	}
	repl.ResourceAdded(target)
	repl.ResourceAdded(sibling)

	target.Annotations[ReplicateFromAnnotation] = "source-b/config"
	storeTestObject(t, repl.Store, target)
	repl.ResourceAdded(target)

	require.Equal(t, "B", target.Data["value"])
	require.Equal(t, "source-b/config", repl.DependentMap["target/config"])
	require.NotContains(t, repl.DependencyMap["source-a/config"], "target/config")
	require.Contains(t, repl.DependencyMap["source-a/config"], "target/sibling")
	require.Contains(t, repl.DependencyMap["source-b/config"], "target/config")

	sourceA.Data["value"] = "A updated"
	storeTestObject(t, repl.Store, sourceA)
	repl.ResourceAdded(sourceA)
	require.Equal(t, "B", target.Data["value"], "updates from the old source must not affect a rebound target")
	require.Equal(t, "A updated", sibling.Data["value"], "rebinding one target must preserve its sibling")

	repl.ResourceDeleted(sourceA)
	require.Equal(t, "B", target.Data["value"], "deleting the old source must not affect the rebound target")
	require.Contains(t, repl.DependencyMap["source-a/config"], "target/sibling")

	sourceB.Data["value"] = "B updated"
	storeTestObject(t, repl.Store, sourceB)
	repl.ResourceAdded(sourceB)
	require.Equal(t, "B updated", target.Data["value"])
}

func TestGenericReplicatorRebindingWhenOldSourceIsMissing(t *testing.T) {
	repl := newTestGenericReplicator()
	sourceA := testConfigMap("source-a", "config", "A", "")
	sourceB := testConfigMap("source-b", "config", "B", "")
	target := testConfigMap("target", "config", "", "source-a/config")
	for _, obj := range []interface{}{sourceA, target} {
		storeTestObject(t, repl.Store, obj)
	}
	repl.ResourceAdded(target)

	require.NoError(t, repl.Store.Delete(sourceA))
	repl.ResourceDeleted(sourceA)
	require.Contains(t, repl.DependencyMap["source-a/config"], "target/config",
		"deleting a source must retain dependents that still reference it")
	storeTestObject(t, repl.Store, sourceB)
	target.Annotations[ReplicateFromAnnotation] = "source-b/config"
	storeTestObject(t, repl.Store, target)
	repl.ResourceAdded(target)

	require.Equal(t, "B", target.Data["value"])
	require.Equal(t, "source-b/config", repl.DependentMap["target/config"])
	require.NotContains(t, repl.DependencyMap["source-a/config"], "target/config")
	require.Contains(t, repl.DependencyMap["source-b/config"], "target/config")
}

func TestGenericReplicatorRebindingBeforeNewSourceExists(t *testing.T) {
	repl := newTestGenericReplicator()
	sourceA := testConfigMap("source-a", "config", "A", "")
	target := testConfigMap("target", "config", "", "source-a/config")
	for _, obj := range []interface{}{sourceA, target} {
		storeTestObject(t, repl.Store, obj)
	}
	repl.ResourceAdded(target)

	target.Annotations[ReplicateFromAnnotation] = "source-b/config"
	storeTestObject(t, repl.Store, target)
	repl.ResourceAdded(target) // The missing source is registered before lookup.

	require.Equal(t, "source-b/config", repl.DependentMap["target/config"])
	require.NotContains(t, repl.DependencyMap["source-a/config"], "target/config")
	require.Contains(t, repl.DependencyMap["source-b/config"], "target/config")

	sourceB := testConfigMap("source-b", "config", "B", "")
	storeTestObject(t, repl.Store, sourceB)
	repl.ResourceAdded(sourceB)
	require.Equal(t, "B", target.Data["value"])
}

func TestGenericReplicatorDetachesOnRemovedOrInvalidAnnotation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		annotation string
	}{
		{name: "removed"},
		{name: "invalid", annotation: "source-a/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repl := newTestGenericReplicator()
			source := testConfigMap("source-a", "config", "A", "")
			target := testConfigMap("target", "config", "", "source-a/config")
			for _, obj := range []interface{}{source, target} {
				storeTestObject(t, repl.Store, obj)
			}
			repl.ResourceAdded(target)

			if tc.annotation == "" {
				delete(target.Annotations, ReplicateFromAnnotation)
			} else {
				target.Annotations[ReplicateFromAnnotation] = tc.annotation
			}
			storeTestObject(t, repl.Store, target)
			repl.ResourceAdded(target)

			require.NotContains(t, repl.DependentMap, "target/config")
			require.NotContains(t, repl.DependencyMap["source-a/config"], "target/config")
			require.NotContains(t, repl.DependencyMap, "source-a/config")

			source.Data["value"] = "A updated"
			storeTestObject(t, repl.Store, source)
			repl.ResourceAdded(source)
			repl.ResourceDeleted(source)
			require.Equal(t, "A", target.Data["value"], "detaching must leave target data untouched")
		})
	}
}

func TestGenericReplicatorDeletingTargetRemovesItsDependency(t *testing.T) {
	repl := newTestGenericReplicator()
	source := testConfigMap("source-a", "config", "A", "")
	target := testConfigMap("target", "config", "", "source-a/config")
	for _, obj := range []interface{}{source, target} {
		storeTestObject(t, repl.Store, obj)
	}
	repl.ResourceAdded(target)

	repl.ResourceDeleted(target)
	require.NoError(t, repl.Store.Delete(target))
	require.NotContains(t, repl.DependentMap, "target/config")
	require.NotContains(t, repl.DependencyMap["source-a/config"], "target/config")
	require.NotContains(t, repl.DependencyMap, "source-a/config")

	plain := testConfigMap("target", "config", "plain", "")
	storeTestObject(t, repl.Store, plain)
	repl.ResourceAdded(plain)

	source.Data["value"] = "A updated"
	storeTestObject(t, repl.Store, source)
	repl.ResourceAdded(source)
	repl.ResourceDeleted(source)
	require.Equal(t, "plain", plain.Data["value"])
}
