package registration

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestDumpSecretAtomicReplacement(t *testing.T) {
	const key = "config.yaml"

	outputDir := filepath.Join(t.TempDir(), "hub-kubeconfig")
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testSecretName},
		Data:       map[string][]byte{key: []byte("first-payload")},
	}
	kubeClient := kubefake.NewSimpleClientset(secret)

	if err := DumpSecret(t.Context(), kubeClient.CoreV1(), testNamespace, testSecretName, outputDir); err != nil {
		t.Fatalf("unexpected error writing secret: %v", err)
	}

	target := filepath.Join(outputDir, key)
	assertFileMode0600(t, target)
	assertNoTempFiles(t, outputDir)

	// An unchanged payload must not be rewritten.
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(target, oldTime, oldTime); err != nil {
		t.Fatalf("unexpected error setting file time: %v", err)
	}
	if err := DumpSecret(t.Context(), kubeClient.CoreV1(), testNamespace, testSecretName, outputDir); err != nil {
		t.Fatalf("unexpected error dumping unchanged secret: %v", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("unexpected error stating file: %v", err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Errorf("unchanged content was rewritten: expected mod time %v, got %v", oldTime, info.ModTime())
	}
	assertNoTempFiles(t, outputDir)

	// A changed payload must be replaced atomically with the requested mode.
	stored, err := kubeClient.CoreV1().Secrets(testNamespace).Get(t.Context(), testSecretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("unexpected error getting secret: %v", err)
	}
	stored.Data[key] = []byte("second-payload-with-different-length")
	if _, err := kubeClient.CoreV1().Secrets(testNamespace).Update(t.Context(), stored, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("unexpected error updating secret: %v", err)
	}
	if err := DumpSecret(t.Context(), kubeClient.CoreV1(), testNamespace, testSecretName, outputDir); err != nil {
		t.Fatalf("unexpected error updating file: %v", err)
	}

	content, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("unexpected error reading file: %v", err)
	}
	if !bytes.Equal(content, []byte("second-payload-with-different-length")) {
		t.Errorf("unexpected file content: %q", string(content))
	}
	assertFileMode0600(t, target)
	assertNoTempFiles(t, outputDir)
}

func TestWriteFileAtomicCleansTempFileOnRenameError(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target-is-a-directory")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatalf("unexpected error creating target directory: %v", err)
	}

	if err := writeFileAtomic(target, []byte("payload"), 0600); err == nil {
		t.Fatal("expected rename to a directory to fail")
	}

	assertNoTempFiles(t, dir)
}

func TestDumpSecretConcurrentReadersSeeCompleteContents(t *testing.T) {
	if goruntime.GOOS == "windows" {
		t.Skip("Windows cannot atomically replace a file while a reader holds it open; production runs on Linux")
	}

	const key = "config.yaml"

	payloadA := []byte(strings.Repeat("A", 64*1024) + "-END-A")
	payloadB := []byte(strings.Repeat("B", 96*1024) + "-END-B")

	var getCount atomic.Uint64
	kubeClient := kubefake.NewSimpleClientset()
	kubeClient.PrependReactor("get", "secrets", func(_ clienttesting.Action) (bool, k8sruntime.Object, error) {
		payload := payloadA
		if getCount.Add(1)%2 == 0 {
			payload = payloadB
		}
		return true, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: testSecretName},
			Data:       map[string][]byte{key: payload},
		}, nil
	})

	outputDir := filepath.Join(t.TempDir(), "hub-kubeconfig")
	if err := DumpSecret(t.Context(), kubeClient.CoreV1(), testNamespace, testSecretName, outputDir); err != nil {
		t.Fatalf("unexpected error seeding file: %v", err)
	}
	target := filepath.Join(outputDir, key)

	stop := make(chan struct{})
	errCh := make(chan error, 4)
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}

				content, err := os.ReadFile(target)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				if !bytes.Equal(content, payloadA) && !bytes.Equal(content, payloadB) {
					select {
					case errCh <- fmt.Errorf("observed partial file of %d bytes", len(content)):
					default:
					}
					return
				}
			}
		}()
	}

	for i := 0; i < 100; i++ {
		if err := DumpSecret(t.Context(), kubeClient.CoreV1(), testNamespace, testSecretName, outputDir); err != nil {
			close(stop)
			readers.Wait()
			t.Fatalf("unexpected error during concurrent rewrite: %v", err)
		}
	}
	close(stop)
	readers.Wait()

	select {
	case err := <-errCh:
		t.Fatalf("concurrent reader observed a torn file: %v", err)
	default:
	}
	assertNoTempFiles(t, outputDir)
}

func assertFileMode0600(t *testing.T, filename string) {
	t.Helper()

	info, err := os.Stat(filename)
	if err != nil {
		t.Fatalf("unexpected error stating %q: %v", filename, err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("expected %q to be a regular file, got %v", filename, info.Mode())
	}
	// Windows only exposes the read-only attribute through FileMode.Perm, so
	// the exact 0600 assertion is meaningful on Unix-like systems only.
	if goruntime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("expected mode 0600 for %q, got %o", filename, info.Mode().Perm())
	}
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("unexpected error reading dir %q: %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Errorf("found leftover temporary file %q", entry.Name())
		}
	}
}
