// Copyright 2018 The Go Cloud Development Kit Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package memblob

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/blob/drivertest"
	"gocloud.dev/gcerrors"
)

type harness struct {
	prefix string
}

func newHarness(ctx context.Context, t *testing.T, prefix string) (drivertest.Harness, error) {
	t.Helper()

	return &harness{prefix: prefix}, nil
}

func (h *harness) HTTPClient() *http.Client {
	return nil
}

func (h *harness) MakeDriver(ctx context.Context) (driver.Bucket, error) {
	drv := openBucket(nil)
	if h.prefix == "" {
		return drv, nil
	}
	return driver.NewPrefixedBucket(drv, h.prefix), nil
}

func (h *harness) MakeDriverForNonexistentBucket(ctx context.Context) (driver.Bucket, error) {
	// Does not make sense for this driver.
	return nil, nil
}

func (*harness) SupportsCopy() bool               { return true }
func (*harness) SupportsNonSlashDelimiters() bool { return true }

func (h *harness) Close() {}

func TestConformance(t *testing.T) {
	newHarnessNoPrefix := func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()

		return newHarness(ctx, t, "")
	}
	drivertest.RunConformanceTests(t, newHarnessNoPrefix, nil)
}

func TestConformanceWithPrefix(t *testing.T) {
	const prefix = "some/prefix/dir/"
	newHarnessWithPrefix := func(ctx context.Context, t *testing.T) (drivertest.Harness, error) {
		t.Helper()

		return newHarness(ctx, t, prefix)
	}
	drivertest.RunConformanceTests(t, newHarnessWithPrefix, nil)
}

func BenchmarkMemblob(b *testing.B) {
	drivertest.RunBenchmarks(b, OpenBucket(nil))
}

func TestOpenBucketFromURL(t *testing.T) {
	tests := []struct {
		URL     string
		WantErr bool
	}{
		// OK.
		{"mem://", false},
		// NoMD5.
		{"mem://?nomd5", false},
		// With prefix.
		{"mem://?prefix=foo/bar", false},
		// Invalid parameter.
		{"mem://?param=value", true},
	}

	ctx := context.Background()
	for _, test := range tests {
		b, err := blob.OpenBucket(ctx, test.URL)
		if b != nil {
			defer func(b *blob.Bucket) {
				if err := b.Close(); err != nil {
					t.Errorf("failed to Close: %v", err)
				}
			}(b)
		}
		if (err != nil) != test.WantErr {
			t.Errorf("%s: got error %v, want error %v", test.URL, err, test.WantErr)
		}
	}
}

// ifGeneration returns the options of a write conditional on the generation
// of the blob.
func ifGeneration(gen Generation) *blob.WriterOptions {
	return &blob.WriterOptions{
		BeforeWrite: func(as func(any) bool) error {
			var conds *WriteConditions
			if !as(&conds) {
				return errors.New("got no *WriteConditions")
			}
			conds.GenerationMatch = gen
			return nil
		},
	}
}

// readGeneration returns the generation of the blob, read with a reader.
func readGeneration(t *testing.T, b *blob.Bucket, key string) Generation {
	t.Helper()
	r, err := b.NewReader(context.Background(), key, nil)
	if err != nil {
		t.Fatalf("opening the reader: %v", err)
	}
	defer func() { _ = r.Close() }()
	var gen Generation
	if !r.As(&gen) {
		t.Fatal("got no Generation from the reader")
	}
	return gen
}

// TestWriteGenerationMatch checks that a write conditional on the generation
// of a blob succeeds on its current generation, and fails with
// FailedPrecondition, leaving the blob as it is, when the blob was written,
// copied over or deleted since.
func TestWriteGenerationMatch(t *testing.T) {
	ctx := context.Background()
	b := OpenBucket(nil)
	defer func() { _ = b.Close() }()

	tests := map[string]struct {
		change      func(t *testing.T, key string)
		wantContent string // empty for a deleted blob
		wantErr     bool
	}{
		"current generation": {wantContent: "new"},
		"blob written since": {
			change: func(t *testing.T, key string) {
				if err := b.WriteAll(ctx, key, []byte("other"), nil); err != nil {
					t.Fatal(err)
				}
			},
			wantContent: "other",
			wantErr:     true,
		},
		"blob copied over since": {
			change: func(t *testing.T, key string) {
				if err := b.WriteAll(ctx, key+"-src", []byte("other"), nil); err != nil {
					t.Fatal(err)
				}
				if err := b.Copy(ctx, key, key+"-src", nil); err != nil {
					t.Fatal(err)
				}
				// The copy has a generation of its own.
				if readGeneration(t, b, key) == readGeneration(t, b, key+"-src") {
					t.Error("got the generation of the source for the copy, want a new one")
				}
			},
			wantContent: "other",
			wantErr:     true,
		},
		"blob deleted since": {
			change: func(t *testing.T, key string) {
				if err := b.Delete(ctx, key); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		"blob deleted and written again since": {
			change: func(t *testing.T, key string) {
				if err := b.Delete(ctx, key); err != nil {
					t.Fatal(err)
				}
				if err := b.WriteAll(ctx, key, []byte("other"), nil); err != nil {
					t.Fatal(err)
				}
			},
			wantContent: "other",
			wantErr:     true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			key := "key-" + strings.ReplaceAll(name, " ", "-")
			if err := b.WriteAll(ctx, key, []byte("existing"), nil); err != nil {
				t.Fatal(err)
			}
			gen := readGeneration(t, b, key)
			attrs, err := b.Attributes(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			var attrsGen Generation
			if !attrs.As(&attrsGen) || attrsGen != gen {
				t.Errorf("got the generation %v from the attributes, want %v", attrsGen, gen)
			}
			if tc.change != nil {
				tc.change(t, key)
			}

			err = b.WriteAll(ctx, key, []byte("new"), ifGeneration(gen))
			switch {
			case tc.wantErr && gcerrors.Code(err) != gcerrors.FailedPrecondition:
				t.Errorf("got the error %v, want FailedPrecondition", err)
			case !tc.wantErr && err != nil:
				t.Errorf("got the error %v, want none", err)
			}

			got, err := b.ReadAll(ctx, key)
			switch {
			case tc.wantContent == "" && gcerrors.Code(err) != gcerrors.NotFound:
				t.Errorf("got the blob %q, %v, want it kept deleted", got, err)
			case tc.wantContent != "" && string(got) != tc.wantContent:
				t.Errorf("got the blob %q, %v, want %q", got, err, tc.wantContent)
			case tc.wantContent != "" && readGeneration(t, b, key) == gen:
				t.Errorf("got the generation %v read before, want a new one", gen)
			}
		})
	}
}

// TestConcurrentConditionalWrites checks that of concurrent writes conditional
// on the same generation, or IfNotExist, exactly one succeeds and the others
// fail with FailedPrecondition.
func TestConcurrentConditionalWrites(t *testing.T) {
	ctx := context.Background()
	const writers = 8

	tests := map[string]struct {
		existing bool
		opts     func(Generation) *blob.WriterOptions
	}{
		"GenerationMatch": {existing: true, opts: ifGeneration},
		"IfNotExist":      {opts: func(Generation) *blob.WriterOptions { return &blob.WriterOptions{IfNotExist: true} }},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			b := OpenBucket(nil)
			defer func() { _ = b.Close() }()
			var gen Generation
			if tc.existing {
				if err := b.WriteAll(ctx, "key", []byte("existing"), nil); err != nil {
					t.Fatal(err)
				}
				gen = readGeneration(t, b, "key")
			}
			ws := make([]*blob.Writer, writers)
			for i := range ws {
				w, err := b.NewWriter(ctx, "key", tc.opts(gen))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Fprintf(w, "writer %d", i); err != nil {
					t.Fatal(err)
				}
				ws[i] = w
			}
			errs := make([]error, writers)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i, w := range ws {
				wg.Go(func() {
					<-start
					errs[i] = w.Close()
				})
			}
			close(start)
			wg.Wait()

			var won []int
			for i, err := range errs {
				switch {
				case err == nil:
					won = append(won, i)
				case gcerrors.Code(err) != gcerrors.FailedPrecondition:
					t.Errorf("got the error %v from writer %d, want FailedPrecondition", err, i)
				}
			}
			if len(won) != 1 {
				t.Fatalf("writers %v succeeded, want exactly one", won)
			}
			if got, err := b.ReadAll(ctx, "key"); err != nil || string(got) != fmt.Sprintf("writer %d", won[0]) {
				t.Errorf("got the blob %q, %v, want the one of writer %d", got, err, won[0])
			}
		})
	}
}
