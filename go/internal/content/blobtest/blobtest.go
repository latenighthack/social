// Package blobtest is the shared conformance suite every content.BlobStore must pass.
package blobtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/latenighthack/social/go/internal/content"
)

// Run executes the suite. newStore must return an empty, isolated store for each call.
func Run(t *testing.T, newStore func(t *testing.T) content.BlobStore) {
	ctx := context.Background()
	body := func(s string) io.Reader { return strings.NewReader(s) }
	read := func(t *testing.T, st content.BlobStore, key, version string) string {
		t.Helper()
		rc, _, err := st.Read(ctx, key, version)
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		defer rc.Close()
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	put := func(t *testing.T, st content.BlobStore, key, s string) content.ObjectInfo {
		t.Helper()
		info, err := st.Put(ctx, key, body(s), content.PutOptions{})
		if err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
		return info
	}

	t.Run("PutStatRead", func(t *testing.T) {
		st := newStore(t)
		info := put(t, st, "staging/a1", "hello")
		if info.Size != 5 || info.Version == "" {
			t.Fatalf("bad info %+v", info)
		}
		got, err := st.Stat(ctx, "staging/a1", info.Version)
		if err != nil || got.Version != info.Version || got.Size != 5 {
			t.Fatalf("stat %+v %v", got, err)
		}
		if read(t, st, "staging/a1", info.Version) != "hello" {
			t.Fatal("bytes differ")
		}
	})
	t.Run("MissingAndVersionMismatch", func(t *testing.T) {
		st := newStore(t)
		if _, err := st.Stat(ctx, "staging/none", ""); !errors.Is(err, content.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
		if _, _, err := st.Read(ctx, "staging/none", ""); !errors.Is(err, content.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
		put(t, st, "staging/a1", "hello")
		if _, err := st.Stat(ctx, "staging/a1", "not-the-version"); !errors.Is(err, content.ErrVersionMismatch) {
			t.Fatalf("want ErrVersionMismatch, got %v", err)
		}
		if _, _, err := st.Read(ctx, "staging/a1", "not-the-version"); !errors.Is(err, content.ErrVersionMismatch) {
			t.Fatalf("want ErrVersionMismatch, got %v", err)
		}
	})
	t.Run("ReplaceChangesVersion", func(t *testing.T) {
		st := newStore(t)
		v1 := put(t, st, "staging/a1", "one")
		v2 := put(t, st, "staging/a1", "two!")
		if v1.Version == v2.Version {
			t.Fatal("version must change with bytes")
		}
		if _, err := st.Stat(ctx, "staging/a1", v1.Version); !errors.Is(err, content.ErrVersionMismatch) {
			t.Fatalf("old version must mismatch, got %v", err)
		}
	})
	t.Run("LimitsLeaveNoObject", func(t *testing.T) {
		st := newStore(t)
		if _, err := st.Put(ctx, "staging/big", body("0123456789"), content.PutOptions{MaxBytes: 4}); !errors.Is(err, content.ErrTooLarge) {
			t.Fatalf("want ErrTooLarge, got %v", err)
		}
		if _, err := st.Put(ctx, "staging/short", body("abc"), content.PutOptions{ExactSize: 4}); !errors.Is(err, content.ErrSizeMismatch) {
			t.Fatalf("want ErrSizeMismatch, got %v", err)
		}
		for _, k := range []string{"staging/big", "staging/short"} {
			if _, err := st.Stat(ctx, k, ""); !errors.Is(err, content.ErrNotFound) {
				t.Fatalf("%s must not exist: %v", k, err)
			}
		}
	})
	t.Run("FailedPutKeepsPreviousObject", func(t *testing.T) {
		st := newStore(t)
		v1 := put(t, st, "staging/a1", "good")
		if _, err := st.Put(ctx, "staging/a1", io.MultiReader(body("par"), errReader{}), content.PutOptions{}); err == nil {
			t.Fatal("interrupted body must fail")
		}
		if read(t, st, "staging/a1", v1.Version) != "good" {
			t.Fatal("interrupted put must not damage the previous object")
		}
	})
	t.Run("InvalidKeys", func(t *testing.T) {
		st := newStore(t)
		for _, k := range []string{"", "../x", "a/../b", "/abs", "UP/case", "a//b", ".hidden"} {
			if _, err := st.Put(ctx, k, body("x"), content.PutOptions{}); !errors.Is(err, content.ErrInvalidKey) {
				t.Fatalf("key %q: want ErrInvalidKey, got %v", k, err)
			}
		}
	})
	t.Run("FinalizePinsAndIsImmutable", func(t *testing.T) {
		st := newStore(t)
		v := put(t, st, "staging/a1", "accepted")
		fin, err := st.Finalize(ctx, content.FinalizeRequest{Src: "staging/a1", SrcVersion: v.Version, Dst: "blobs/f1", ContentType: "image/png"})
		if err != nil || fin.Version != v.Version || fin.Size != 8 {
			t.Fatalf("finalize %+v %v", fin, err)
		}
		// A still-valid upload URL replaces staging bytes; the final object must not change.
		put(t, st, "staging/a1", "REPLACED!")
		if read(t, st, "blobs/f1", v.Version) != "accepted" {
			t.Fatal("final bytes changed after staging replacement")
		}
		// Deleting staging leaves the final object.
		if err := st.Delete(ctx, "staging/a1"); err != nil {
			t.Fatal(err)
		}
		if read(t, st, "blobs/f1", v.Version) != "accepted" {
			t.Fatal("final bytes lost with staging")
		}
	})
	t.Run("FinalizeIdempotent", func(t *testing.T) {
		st := newStore(t)
		v := put(t, st, "staging/a1", "same")
		req := content.FinalizeRequest{Src: "staging/a1", SrcVersion: v.Version, Dst: "blobs/f1"}
		a, err := st.Finalize(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		b, err := st.Finalize(ctx, req)
		if err != nil || a.Version != b.Version {
			t.Fatalf("second finalize %+v %v", b, err)
		}
	})
	t.Run("FinalizeRefusesOverwriteStaleAndMissing", func(t *testing.T) {
		st := newStore(t)
		v1 := put(t, st, "staging/a1", "first")
		if _, err := st.Finalize(ctx, content.FinalizeRequest{Src: "staging/a1", SrcVersion: v1.Version, Dst: "blobs/f1"}); err != nil {
			t.Fatal(err)
		}
		v2 := put(t, st, "staging/a2", "other")
		if _, err := st.Finalize(ctx, content.FinalizeRequest{Src: "staging/a2", SrcVersion: v2.Version, Dst: "blobs/f1"}); !errors.Is(err, content.ErrExists) {
			t.Fatalf("want ErrExists, got %v", err)
		}
		if read(t, st, "blobs/f1", "") != "first" {
			t.Fatal("immutable object was replaced")
		}
		if _, err := st.Finalize(ctx, content.FinalizeRequest{Src: "staging/a2", SrcVersion: v1.Version, Dst: "blobs/f2"}); !errors.Is(err, content.ErrVersionMismatch) {
			t.Fatalf("want ErrVersionMismatch, got %v", err)
		}
		if _, err := st.Stat(ctx, "blobs/f2", ""); !errors.Is(err, content.ErrNotFound) {
			t.Fatalf("stale finalize must not create dst: %v", err)
		}
		if _, err := st.Finalize(ctx, content.FinalizeRequest{Src: "staging/none", SrcVersion: v1.Version, Dst: "blobs/f3"}); !errors.Is(err, content.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})
	t.Run("DeleteIdempotent", func(t *testing.T) {
		st := newStore(t)
		put(t, st, "staging/a1", "x")
		for i := 0; i < 2; i++ {
			if err := st.Delete(ctx, "staging/a1"); err != nil {
				t.Fatalf("delete %d: %v", i, err)
			}
		}
		if _, err := st.Stat(ctx, "staging/a1", ""); !errors.Is(err, content.ErrNotFound) {
			t.Fatalf("want ErrNotFound, got %v", err)
		}
	})
	t.Run("ConcurrentReadersSeeCompleteBytes", func(t *testing.T) {
		st := newStore(t)
		big := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB
		small := []byte("short")
		put(t, st, "staging/a1", string(small))
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if _, err := st.Put(ctx, "staging/a1", bytes.NewReader(big), content.PutOptions{}); err != nil {
					t.Errorf("put: %v", err)
					return
				}
			}
		}()
		for i := 0; i < 50; i++ {
			rc, _, err := st.Read(ctx, "staging/a1", "")
			if err != nil {
				continue // a replaced version may legitimately be mid-swap on object stores
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			if !bytes.Equal(b, small) && !bytes.Equal(b, big) {
				t.Fatalf("observed a partial object of %d bytes", len(b))
			}
		}
		wg.Wait()
	})
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }
