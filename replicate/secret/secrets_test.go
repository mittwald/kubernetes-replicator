package secret

import (
	"bytes"
	"context"
	"fmt"
	"k8s.io/client-go/tools/clientcmd"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mittwald/kubernetes-replicator/replicate/common"
	pkgerrors "github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

func namespacePrefix() string {
	//	Mon Jan 2 15:04:05 -0700 MST 2006
	return "test-repl-" + time.Now().Format("060102150405") + "-"
}

type EventHandlerFuncs struct {
	AddFunc    func(wg *sync.WaitGroup, obj any)
	UpdateFunc func(wg *sync.WaitGroup, oldObj, newObj any)
	DeleteFunc func(wg *sync.WaitGroup, obj any)
}

type PlainFormatter struct {
}

func (pf *PlainFormatter) Format(entry *log.Entry) ([]byte, error) {
	var b *bytes.Buffer
	if entry.Buffer != nil {
		b = entry.Buffer
	} else {
		b = &bytes.Buffer{}
	}

	b.WriteString(entry.Time.Format("15:04:05") + " ")
	b.WriteString(fmt.Sprintf("%-8s", strings.ToUpper(entry.Level.String())))
	b.WriteString(entry.Message)

	if val, ok := entry.Data[log.ErrorKey]; ok {
		b.WriteByte('\n')
		b.WriteString(fmt.Sprint(val))
	}

	b.WriteByte('\n')
	return b.Bytes(), nil
}

// testPushPolicy allows the namespaces created by the tests ("<prefix>test...") to push into other namespaces.
func testPushPolicy(t *testing.T) *common.PushPolicy {
	policy, err := common.NewPushPolicy([]string{"test-repl-[0-9]+-test.*"})
	require.NoError(t, err)
	return policy
}

func setupRealClientSet(t *testing.T) *kubernetes.Clientset {
	kubeconfig := os.Getenv("KUBECONFIG")
	//is KUBECONFIG is not specified try to use the local KUBECONFIG or the in cluster config
	if len(kubeconfig) == 0 {
		if home := homeDir(); home != "" && home != "/root" {
			kubeconfig = filepath.Join(home, ".kube", "config")
		}
	}

	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	require.NoError(t, err)

	return kubernetes.NewForConfigOrDie(config)
}

func TestSecretReplicator(t *testing.T) {

	log.SetLevel(log.TraceLevel)
	log.SetFormatter(&PlainFormatter{})

	client := setupRealClientSet(t)
	filter, err := common.NewNamespaceFilter([]string{})
	require.NoError(t, err)

	repl := NewReplicator(client, 60*time.Second, false, false, filter, testPushPolicy(t))
	go repl.Run()

	time.Sleep(200 * time.Millisecond)

	prefix := namespacePrefix()

	ns := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: prefix + "test",
		},
	}

	nsData, err := client.CoreV1().Namespaces().Create(context.TODO(), &ns, metav1.CreateOptions{})
	require.NoError(t, err)

	ns2 := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: prefix + "test2",
			Labels: map[string]string{
				"foo": "bar",
			}},
	}
	_, err = client.CoreV1().Namespaces().Create(context.TODO(), &ns2, metav1.CreateOptions{})
	require.NoError(t, err)

	defer func() {
		_ = client.CoreV1().Namespaces().Delete(context.TODO(), ns.Name, metav1.DeleteOptions{})
		_ = client.CoreV1().Namespaces().Delete(context.TODO(), ns2.Name, metav1.DeleteOptions{})
	}()

	secrets := client.CoreV1().Secrets(prefix + "test")

	const MaxWaitTime = 1000 * time.Millisecond
	t.Run("replicates from existing secret", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "true",
					common.ReplicationAllowedNamespaces: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello World"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
		}

		wg, stop := waitForSecrets(client, 3, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj any) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
			UpdateFunc: func(wg *sync.WaitGroup, oldObj, newObj any) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		_, err = secrets.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err := secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello World"), updTarget.Data["foo"])
	})

	t.Run("replicates honours ReplicationAllowed tag", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-repl-allowed",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "false",
					common.ReplicationAllowedNamespaces: ns2.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello World"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target-repl-allowed",
				Namespace: ns2.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj any) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		_, err = secrets2.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err := secrets2.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotEqual(t, []byte("Hello World"), updTarget.Data["foo"])
	})

	t.Run("replicates keeps originally present values", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source3",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "true",
					common.ReplicationAllowedNamespaces: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello World"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target3",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 3, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj any) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
			UpdateFunc: func(wg *sync.WaitGroup, oldObj, newObj any) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})
		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		_, err = secrets.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err := secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello World"), updTarget.Data["foo"])
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("replication removes keys removed from source secret", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source2",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "true",
					common.ReplicationAllowedNamespaces: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target2",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
		}

		wg, stop := waitForSecrets(client, 3, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj any) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
			UpdateFunc: func(wg *sync.WaitGroup, oldObj, newObj any) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		_, err = secrets.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err := secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
	})

	t.Run("replication does not remove original values", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source4",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "true",
					common.ReplicationAllowedNamespaces: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target4",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 3, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		_, err = secrets.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err := secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("replication is pushed to other namespaces", func(t *testing.T) {
		sourceLabels := map[string]string{
			"foo":   "bar",
			"hello": "world",
		}
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-pushed-to-other-ns",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: prefix + "test2",
				},
				Labels: sourceLabels,
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})
		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})

		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])
		require.True(t, reflect.DeepEqual(sourceLabels, updTarget.Labels))

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		fmt.Printf("removing key foo from source secret\n")
		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		fmt.Printf("source secret patched\n")
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("replication is pushed to other namespaces without ownerReferences", func(t *testing.T) {
		sourceLabels := map[string]string{
			"foo":   "bar",
			"hello": "world",
		}
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-pushed-to-other-without-owner-references",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: prefix + "test2",
				},
				Labels: sourceLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "Namespace",
					Name:       nsData.Name,
					UID:        nsData.UID,
				}},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})
		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})

		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])
		require.True(t, reflect.DeepEqual(sourceLabels, updTarget.Labels))

		require.Equal(t, []metav1.OwnerReference(nil), updTarget.OwnerReferences)
		require.NotEqual(t, source.OwnerReferences, updTarget.OwnerReferences)

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("replication is pushed to other namespaces with ownerReferences", func(t *testing.T) {
		sourceLabels := map[string]string{
			"foo":   "bar",
			"hello": "world",
		}
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-pushed-to-other-with-owner-references",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo:         prefix + "test2",
					common.KeepOwnerReferences: "true",
				},
				Labels: sourceLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "Namespace",
					Name:       nsData.Name,
					UID:        nsData.UID,
				}},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})
		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})

		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])
		require.True(t, reflect.DeepEqual(sourceLabels, updTarget.Labels))

		require.Equal(t, source.OwnerReferences, updTarget.OwnerReferences)

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("replication is pushed to other namespaces and strip labels", func(t *testing.T) {
		sourceLabels := map[string]string{
			"foo":   "bar",
			"hello": "world",
		}
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-pushed-to-other-with-strip-labels",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: prefix + "test2",
					common.StripLabels: "true",
				},
				Labels: sourceLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "v1",
					Kind:       "Namespace",
					Name:       nsData.Name,
					UID:        nsData.UID,
				}},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})
		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})

		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])
		require.False(t, reflect.DeepEqual(sourceLabels, updTarget.Labels))

		require.Equal(t, map[string]string(nil), updTarget.Labels)
	})

	t.Run("replication is pushed to other namespaces by label selector", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-pushed-to-other-ns-by-label",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateToMatching: "foo",
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})
		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})

		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("replication updates existing secrets", func(t *testing.T) {
		secrets2 := client.CoreV1().Secrets(prefix + "test2")

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-repl-updates-existing",
				Namespace: ns2.Name,
				Annotations: map[string]string{
					// existing objects are only taken over if they are attributed to the source
					common.ReplicatedFromSourceAnnotation: ns.Name + "/source-repl-updates-existing",
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{},
		}

		_, err = secrets2.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		time.Sleep(100 * time.Millisecond)

		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-repl-updates-existing",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: prefix + "test2",
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		time.Sleep(300 * time.Millisecond)

		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})

		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])

		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		time.Sleep(300 * time.Millisecond)

		updTarget, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("secrets are replicated when new namespace is created", func(t *testing.T) {
		namespaceName := prefix + "test-repl-new-ns"
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source6",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: namespaceName,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		ns3 := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName}}

		wg, stop = waitForNamespaces(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				ns := obj.(*corev1.Namespace)
				if ns.Name == ns3.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		wg2, stop2 := waitForSecrets(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == ns3.Name && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err = client.CoreV1().Namespaces().Create(context.TODO(), &ns3, metav1.CreateOptions{})
		require.NoError(t, err)

		defer func() {
			_ = client.CoreV1().Namespaces().Delete(context.TODO(), ns3.Name, metav1.DeleteOptions{})
		}()

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		waitWithTimeout(wg2, MaxWaitTime)
		close(stop2)

		secrets3 := client.CoreV1().Secrets(namespaceName)
		updTarget, err := secrets3.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, objOld interface{}, objNew interface{}) {
				secret := objOld.(*corev1.Secret)
				if secret.Namespace == ns3.Name && secret.Name == source.Name {
					log.Debugf("UpdateFunc %+v", objOld)
					wg.Done()
				}
			},
		})
		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets3.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("does not replicate a secret onto its own namespace (replicate-to-matching self-match)", func(t *testing.T) {
		// When a replicate-to-matching selector also matches the source secret's
		// own namespace, the secret must NOT be replicated onto itself. Doing so
		// updates the source object, which re-triggers the informer and produces
		// an infinite reconciliation loop.
		selfNsName := prefix + "test-self-match"
		selfNs := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   selfNsName,
				Labels: map[string]string{"self-match": "yes"},
			},
		}
		_, err := client.CoreV1().Namespaces().Create(context.TODO(), &selfNs, metav1.CreateOptions{})
		require.NoError(t, err)
		defer func() {
			_ = client.CoreV1().Namespaces().Delete(context.TODO(), selfNsName, metav1.DeleteOptions{})
		}()

		selfSecrets := client.CoreV1().Secrets(selfNsName)
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "self-source",
				Namespace: selfNsName,
				Annotations: map[string]string{
					// Selector matches this secret's OWN namespace label.
					common.ReplicateToMatching: "self-match=yes",
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"foo": []byte("Hello Foo")},
		}
		created, err := selfSecrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		// Allow the replicator time to (pre-fix, incorrectly) act on the source.
		time.Sleep(2 * time.Second)

		after, err := selfSecrets.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		// The replicated-from-version annotation is only ever stamped on a
		// replication *target*; the source must never carry it.
		require.NotContains(t, after.Annotations, common.ReplicatedFromVersionAnnotation,
			"source secret was replicated onto itself (self-replication loop)")

		// Without a self-write the source's resourceVersion stays stable.
		require.Equal(t, created.ResourceVersion, after.ResourceVersion,
			"source secret resourceVersion changed, indicating a self-replication loop")
	})

	t.Run("does not replicate a secret onto its own namespace (replicate-to pattern self-match)", func(t *testing.T) {
		// Same self-replication guard as above, but for the replicate-to
		// (namespace pattern) strategy: a pattern that matches the source's own
		// namespace must NOT cause the secret to be replicated onto itself.
		selfNsName := prefix + "test-self-pattern"
		selfNs := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: selfNsName},
		}
		_, err := client.CoreV1().Namespaces().Create(context.TODO(), &selfNs, metav1.CreateOptions{})
		require.NoError(t, err)
		defer func() {
			_ = client.CoreV1().Namespaces().Delete(context.TODO(), selfNsName, metav1.DeleteOptions{})
		}()

		selfSecrets := client.CoreV1().Secrets(selfNsName)
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "self-source",
				Namespace: selfNsName,
				Annotations: map[string]string{
					// Pattern matches this secret's OWN namespace.
					common.ReplicateTo: selfNsName,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"foo": []byte("Hello Foo")},
		}
		created, err := selfSecrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		// Allow the replicator time to act on the source.
		time.Sleep(2 * time.Second)

		after, err := selfSecrets.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		require.NotContains(t, after.Annotations, common.ReplicatedFromVersionAnnotation,
			"source secret was replicated onto itself (self-replication loop)")
		require.Equal(t, created.ResourceVersion, after.ResourceVersion,
			"source secret resourceVersion changed, indicating a self-replication loop")
	})

	t.Run("secrets are replicated when new namespace is created with label", func(t *testing.T) {
		namespaceName := prefix + "test-repl-new-ns-label"
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source6-with-label",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateToMatching: "foo=veryspecificvalue",
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		ns3 := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespaceName,
				Labels: map[string]string{
					"foo": "veryspecificvalue",
				},
			},
		}

		wg, stop = waitForNamespaces(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				ns := obj.(*corev1.Namespace)
				if ns.Name == ns3.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		wg2, stop2 := waitForSecrets(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == ns3.Name && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err = client.CoreV1().Namespaces().Create(context.TODO(), &ns3, metav1.CreateOptions{})
		require.NoError(t, err)

		defer func() {
			_ = client.CoreV1().Namespaces().Delete(context.TODO(), ns3.Name, metav1.DeleteOptions{})
		}()

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		waitWithTimeout(wg2, MaxWaitTime)
		close(stop2)

		secrets3 := client.CoreV1().Secrets(namespaceName)
		updTarget, err := secrets3.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), updTarget.Data["foo"])

		wg, stop = waitForSecrets(client, 1, EventHandlerFuncs{
			UpdateFunc: func(wg *sync.WaitGroup, objOld interface{}, objNew interface{}) {
				secret := objOld.(*corev1.Secret)
				if secret.Namespace == ns3.Name && secret.Name == source.Name {
					log.Debugf("UpdateFunc %+v", objOld)
					wg.Done()
				}
			},
		})
		_, err = secrets.Patch(context.TODO(), source.Name, types.JSONPatchType, []byte(`[{"op": "remove", "path": "/data/foo"}]`), metav1.PatchOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		updTarget, err = secrets3.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		_, hasFoo := updTarget.Data["foo"]
		require.False(t, hasFoo)
		require.Equal(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("secrets updated when namespace is deleted", func(t *testing.T) {
		ns4 := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "test4"}}

		wg, stop := waitForNamespaces(client, 1, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				ns := obj.(*corev1.Namespace)
				if ns.Name == ns4.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err = client.CoreV1().Namespaces().Create(context.TODO(), &ns4, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source-ns-delete",
				Namespace: ns4.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "true",
					common.ReplicationAllowedNamespaces: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target-ns-delete",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
		}

		wg, stop = waitForSecrets(client, 3, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
			UpdateFunc: func(wg *sync.WaitGroup, oldObj interface{}, newObj interface{}) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		secrets4 := client.CoreV1().Secrets(prefix + "test4")

		_, err := secrets4.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		_, err = secrets.Create(context.TODO(), &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		wg, stop = waitForNamespaces(client, 1, EventHandlerFuncs{
			DeleteFunc: func(wg *sync.WaitGroup, obj interface{}) {
				ns := obj.(*corev1.Namespace)
				if ns.Name == ns4.Name {
					log.Debugf("DeleteFunc %+v", obj)
					wg.Done()
				}
			},
		})

		err = client.CoreV1().Namespaces().Delete(context.TODO(), ns4.Name, metav1.DeleteOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime*10)
		close(stop)

		nsfound, err := client.CoreV1().Namespaces().Get(context.TODO(), ns4.Name, metav1.GetOptions{})
		require.Condition(t, func() bool { return errors.IsNotFound(err) }, "Expected no namespace but got: %v; %v", nsfound, err)

		updTarget, err := secrets.Get(context.TODO(), target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NotEqual(t, []byte("Hello Bar"), updTarget.Data["bar"])
	})

	t.Run("deleting a secret deletes it in other namespaces", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source7",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: prefix + "test2",
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello Foo"),
				"bar": []byte("Hello Bar"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		_, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)

		wg, stop = waitForSecrets(client, 2, EventHandlerFuncs{
			DeleteFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("DeleteFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("DeleteFunc %+v", obj)
					wg.Done()
				}
			},
		})

		err = secrets.Delete(context.TODO(), source.Name, metav1.DeleteOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		_, err = secrets.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.Condition(t, func() bool { return errors.IsNotFound(err) }, "Expected not found, but got a secret in namespace test: %+v", err)

		_, err = secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.Condition(t, func() bool { return errors.IsNotFound(err) }, "Expected not found, but got: %+v", err)
	})

	t.Run("replication properly replicates type", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source8",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: prefix + "test2",
				},
			},
			Type: corev1.SecretTypeDockercfg,
			Data: map[string][]byte{
				".dockerconfigjson": []byte("{}"),
				".dockercfg":        []byte("{}"),
			},
		}

		wg, stop := waitForSecrets(client, 2, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj interface{}) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == prefix+"test2" && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)
		close(stop)

		secrets2 := client.CoreV1().Secrets(prefix + "test2")
		updTarget, err := secrets2.Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("{}"), updTarget.Data[".dockercfg"])
		require.Equal(t, corev1.SecretTypeDockercfg, updTarget.Type)

	})

	t.Run("push replication does not overwrite or delete secrets it did not create", func(t *testing.T) {
		secrets2 := client.CoreV1().Secrets(ns2.Name)

		victim := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "push-victim",
				Namespace: ns2.Name,
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"foo": []byte("original")},
		}
		_, err := secrets2.Create(context.TODO(), &victim, metav1.CreateOptions{})
		require.NoError(t, err)

		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "push-victim",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: ns2.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"foo": []byte("attacker")},
		}
		_, err = secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		time.Sleep(time.Second)

		updVictim, err := secrets2.Get(context.TODO(), victim.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("original"), updVictim.Data["foo"])
		require.NotContains(t, updVictim.Annotations, common.ReplicatedFromSourceAnnotation)

		err = secrets.Delete(context.TODO(), source.Name, metav1.DeleteOptions{})
		require.NoError(t, err)

		time.Sleep(time.Second)

		updVictim, err = secrets2.Get(context.TODO(), victim.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("original"), updVictim.Data["foo"])
	})

	t.Run("deleting a source does not delete secrets in namespaces only matched by an unanchored pattern", func(t *testing.T) {
		secrets2 := client.CoreV1().Secrets(ns2.Name)

		victim := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "unanchored-victim",
				Namespace: ns2.Name,
			},
			Type: corev1.SecretTypeOpaque,
		}
		_, err := secrets2.Create(context.TODO(), &victim, metav1.CreateOptions{})
		require.NoError(t, err)

		// "<prefix>test" is a substring of "<prefix>test2", but does not match it as a whole
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "unanchored-victim",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateTo: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
		}
		_, err = secrets.Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		time.Sleep(500 * time.Millisecond)

		err = secrets.Delete(context.TODO(), source.Name, metav1.DeleteOptions{})
		require.NoError(t, err)

		time.Sleep(time.Second)

		_, err = secrets2.Get(context.TODO(), victim.Name, metav1.GetOptions{})
		require.NoError(t, err)
	})

	t.Run("push replication from a namespace that is not allowed requires consent of the target namespace", func(t *testing.T) {
		untrustedNs := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "untrusted"}}
		consentingNs := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name:        prefix + "test-consenting",
			Annotations: map[string]string{common.AllowPushFrom: untrustedNs.Name},
		}}

		for _, n := range []corev1.Namespace{untrustedNs, consentingNs} {
			_, err := client.CoreV1().Namespaces().Create(context.TODO(), &n, metav1.CreateOptions{})
			require.NoError(t, err)
		}
		defer func() {
			_ = client.CoreV1().Namespaces().Delete(context.TODO(), untrustedNs.Name, metav1.DeleteOptions{})
			_ = client.CoreV1().Namespaces().Delete(context.TODO(), consentingNs.Name, metav1.DeleteOptions{})
		}()

		time.Sleep(500 * time.Millisecond)

		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "untrusted-push",
				Namespace: untrustedNs.Name,
				Annotations: map[string]string{
					common.ReplicateTo: ns2.Name + "," + consentingNs.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{"foo": []byte("Hello Foo")},
		}
		_, err := client.CoreV1().Secrets(untrustedNs.Name).Create(context.TODO(), &source, metav1.CreateOptions{})
		require.NoError(t, err)

		time.Sleep(time.Second)

		_, err = client.CoreV1().Secrets(ns2.Name).Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.Condition(t, func() bool { return errors.IsNotFound(err) }, "Expected not found, but got: %+v", err)

		replica, err := client.CoreV1().Secrets(consentingNs.Name).Get(context.TODO(), source.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello Foo"), replica.Data["foo"])
		require.Equal(t, common.MustGetKey(&source), replica.Annotations[common.ReplicatedFromSourceAnnotation])
	})

}

func TestSecretReplicatorSyncByContent(t *testing.T) {

	log.SetLevel(log.TraceLevel)
	log.SetFormatter(&PlainFormatter{})

	prefix := namespacePrefix()
	client := setupRealClientSet(t)
	ctx := context.TODO()

	filter, err := common.NewNamespaceFilter([]string{})
	require.NoError(t, err)

	repl := NewReplicator(client, 60*time.Second, false, true, filter, testPushPolicy(t))
	go repl.Run()

	time.Sleep(200 * time.Millisecond)

	ns := corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: prefix + "test"}}
	_, err = client.CoreV1().Namespaces().Create(ctx, &ns, metav1.CreateOptions{})
	require.NoError(t, err)

	defer func() {
		_ = client.CoreV1().Namespaces().Delete(ctx, ns.Name, metav1.DeleteOptions{})
	}()

	secrets := client.CoreV1().Secrets(prefix + "test")

	const MaxWaitTime = 1000 * time.Millisecond
	t.Run("enforce reference secret content equals source secret", func(t *testing.T) {
		source := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "source",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicationAllowed:           "true",
					common.ReplicationAllowedNamespaces: ns.Name,
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("Hello World"),
			},
		}

		target := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
		}
		tmpOverwrite := corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "target",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(&source),
				},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				"foo": []byte("manually changed secret"),
			},
		}

		wg, stop := waitForSecrets(client, 6, EventHandlerFuncs{
			AddFunc: func(wg *sync.WaitGroup, obj any) {
				secret := obj.(*corev1.Secret)
				if secret.Namespace == source.Namespace && secret.Name == source.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				} else if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("AddFunc %+v", obj)
					wg.Done()
				}
			},
			UpdateFunc: func(wg *sync.WaitGroup, oldObj, newObj any) {
				secret := oldObj.(*corev1.Secret)
				if secret.Namespace == target.Namespace && secret.Name == target.Name {
					log.Debugf("UpdateFunc %+v -> %+v", oldObj, newObj)
					wg.Done()
				}
			},
		})

		_, err := secrets.Create(ctx, &source, metav1.CreateOptions{})
		require.NoError(t, err)

		_, err = secrets.Create(ctx, &target, metav1.CreateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)

		updTarget, err := secrets.Get(ctx, target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello World"), updTarget.Data["foo"])

		_, err = secrets.Update(ctx, &tmpOverwrite, metav1.UpdateOptions{})
		require.NoError(t, err)

		waitWithTimeout(wg, MaxWaitTime)

		updTarget, err = secrets.Get(ctx, target.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, []byte("Hello World"), updTarget.Data["foo"])

		close(stop)
	})

	t.Run("rebinding a pull secret follows the new source", func(t *testing.T) {
		createSource := func(name, value string) *corev1.Secret {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: ns.Name,
					Annotations: map[string]string{
						common.ReplicationAllowed:           "true",
						common.ReplicationAllowedNamespaces: ns.Name,
					},
				},
				Type: corev1.SecretTypeOpaque,
				Data: map[string][]byte{"credential": []byte(value)},
			}
		}
		getTarget := func() (*corev1.Secret, error) {
			return secrets.Get(ctx, "cred-target", metav1.GetOptions{})
		}
		updateSecret := func(secret *corev1.Secret) {
			_, err := secrets.Update(ctx, secret, metav1.UpdateOptions{})
			require.NoError(t, err)
		}

		sourceA := createSource("cred-a", "credential from A")
		sourceB := createSource("cred-b", "credential from B")
		_, err := secrets.Create(ctx, sourceA, metav1.CreateOptions{})
		require.NoError(t, err)
		_, err = secrets.Create(ctx, sourceB, metav1.CreateOptions{})
		require.NoError(t, err)
		target := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cred-target",
				Namespace: ns.Name,
				Annotations: map[string]string{
					common.ReplicateFromAnnotation: common.MustGetKey(sourceA),
				},
			},
			Type: corev1.SecretTypeOpaque,
		}
		_, err = secrets.Create(ctx, target, metav1.CreateOptions{})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			current, err := getTarget()
			return err == nil && string(current.Data["credential"]) == "credential from A"
		}, 3*time.Second, 20*time.Millisecond)

		target, err = getTarget()
		require.NoError(t, err)
		target.Annotations[common.ReplicateFromAnnotation] = common.MustGetKey(sourceB)
		updateSecret(target)
		require.Eventually(t, func() bool {
			current, err := getTarget()
			return err == nil && string(current.Data["credential"]) == "credential from B"
		}, 3*time.Second, 20*time.Millisecond)

		// Sync-by-content must correct a manual edit using the newly selected source.
		target, err = getTarget()
		require.NoError(t, err)
		target.Data["credential"] = []byte("manual edit")
		updateSecret(target)
		require.Eventually(t, func() bool {
			current, err := getTarget()
			return err == nil && string(current.Data["credential"]) == "credential from B"
		}, 3*time.Second, 20*time.Millisecond)

		sourceA, err = secrets.Get(ctx, sourceA.Name, metav1.GetOptions{})
		require.NoError(t, err)
		sourceA.Data["credential"] = []byte("stale source A")
		updateSecret(sourceA)
		require.NoError(t, secrets.Delete(ctx, sourceA.Name, metav1.DeleteOptions{}))
		time.Sleep(300 * time.Millisecond)
		target, err = getTarget()
		require.NoError(t, err)
		require.Equal(t, []byte("credential from B"), target.Data["credential"],
			"updates and deletion of the old source must not affect the target")

		sourceB, err = secrets.Get(ctx, sourceB.Name, metav1.GetOptions{})
		require.NoError(t, err)
		sourceB.Data["credential"] = []byte("updated source B")
		updateSecret(sourceB)
		require.Eventually(t, func() bool {
			current, err := getTarget()
			return err == nil && string(current.Data["credential"]) == "updated source B"
		}, 3*time.Second, 20*time.Millisecond)

		target, err = getTarget()
		require.NoError(t, err)
		delete(target.Annotations, common.ReplicateFromAnnotation)
		updateSecret(target)
		time.Sleep(300 * time.Millisecond)

		sourceB, err = secrets.Get(ctx, sourceB.Name, metav1.GetOptions{})
		require.NoError(t, err)
		sourceB.Data["credential"] = []byte("detached source B")
		updateSecret(sourceB)
		require.NoError(t, secrets.Delete(ctx, sourceB.Name, metav1.DeleteOptions{}))
		time.Sleep(300 * time.Millisecond)
		target, err = getTarget()
		require.NoError(t, err)
		require.Equal(t, []byte("updated source B"), target.Data["credential"],
			"detaching must preserve the current data through source updates and deletion")
	})

}

type createInformerFunc func(factory informers.SharedInformerFactory) cache.SharedIndexInformer

func waitForObjects(client kubernetes.Interface, count int, eventHandlers EventHandlerFuncs, createInformerFunc createInformerFunc) (wg *sync.WaitGroup, stop chan struct{}) {
	wg = &sync.WaitGroup{}
	wg.Add(count)

	informerFactory := informers.NewSharedInformerFactory(client, 60*time.Second)
	informer := createInformerFunc(informerFactory)
	_, _ = informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) {
			if eventHandlers.AddFunc != nil {
				eventHandlers.AddFunc(wg, obj)
			}
		},
		UpdateFunc: func(oldObj, newObj any) {
			if eventHandlers.UpdateFunc != nil {
				eventHandlers.UpdateFunc(wg, oldObj, newObj)
			}

		},
		DeleteFunc: func(obj any) {
			if eventHandlers.DeleteFunc != nil {
				eventHandlers.DeleteFunc(wg, obj)
			}
		},
	})

	stop = make(chan struct{})
	go informerFactory.Start(stop)

	return
}

func waitForNamespaces(client kubernetes.Interface, count int, eventHandlers EventHandlerFuncs) (wg *sync.WaitGroup, stop chan struct{}) {
	createInformer := func(factory informers.SharedInformerFactory) cache.SharedIndexInformer {
		return factory.Core().V1().Namespaces().Informer()
	}

	return waitForObjects(client, count, eventHandlers, createInformer)
}

func waitForSecrets(client kubernetes.Interface, count int, eventHandlers EventHandlerFuncs) (wg *sync.WaitGroup, stop chan struct{}) {
	createInformer := func(factory informers.SharedInformerFactory) cache.SharedIndexInformer {
		return factory.Core().V1().Secrets().Informer()
	}

	return waitForObjects(client, count, eventHandlers, createInformer)
}

func waitWithTimeout(wg *sync.WaitGroup, timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return
	case <-time.After(timeout):
		err := pkgerrors.Errorf("Timeout hit")
		log.WithError(err).Debugf("Wait timed out")
	}
}

func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	return os.Getenv("USERPROFILE") // windows
}
