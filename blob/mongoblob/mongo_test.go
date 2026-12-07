package mongoblob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/blob/drivertest"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/testing/setup"
)

const (
	serverURIV4 = "mongodb://localhost:27017/?directConnection=true"
	dbName      = "blob-test"
	bucketName1 = "docstore-test-1"
)

type harness struct {
	db *mongo.Database
}

func (h *harness) MakeDriver(_ context.Context) (driver.Bucket, error) {
	return newBucket(h.db.GridFSBucket(options.GridFSBucket().SetName(bucketName1))), nil
}

func (h *harness) MakeDriverForNonexistentBucket(_ context.Context) (driver.Bucket, error) {
	return nil, nil
}

func (h *harness) HTTPClient() *http.Client {
	return nil
}

func (h *harness) SupportsCopy() bool {
	return true
}

func (h *harness) SupportsNonSlashDelimiters() bool {
	return true
}

func (h *harness) Close() {}

func TestConformance(t *testing.T) {
	t.Run("V4", func(t *testing.T) { testConformance(t, serverURIV4) })
}

func testConformance(t *testing.T, serverURI string) {
	client := newTestClient(t, serverURI)
	defer func() { _ = client.Disconnect(context.Background()) }()

	newHarness := func(context.Context, *testing.T) (drivertest.Harness, error) {
		return &harness{client.Database(fmt.Sprintf("%s-%d", dbName, time.Now().UnixNano()))}, nil
	}
	drivertest.RunConformanceTests(t, newHarness, []drivertest.AsTest{verifyAs{}})
}

// verifyAs checks the types the package documentation lists for As.
type verifyAs struct{}

func (verifyAs) Name() string { return "verify As types for mongoblob" }

func (verifyAs) BucketCheck(b *blob.Bucket) error {
	var gb *mongo.GridFSBucket
	if !b.As(&gb) || gb == nil {
		return errors.New("Bucket.As failed for *mongo.GridFSBucket")
	}
	return nil
}

// ErrorCheck checks that the error of a missing blob, which isn't a MongoDB error, isn't taken for one.
func (verifyAs) ErrorCheck(b *blob.Bucket, err error) error {
	var cmdErr mongo.CommandError
	if b.ErrorAs(err, &cmdErr) {
		return errors.New("ErrorAs succeeded for mongo.CommandError on a NotFound error")
	}
	if gcerrors.Code(err) != gcerrors.NotFound {
		return fmt.Errorf("got the error %v, want NotFound", err)
	}
	return nil
}

func (verifyAs) BeforeRead(func(any) bool) error { return nil }

func (verifyAs) BeforeWrite(as func(any) bool) error {
	var conds *WriteConditions
	if !as(&conds) || conds == nil {
		return errors.New("BeforeWrite.As failed for *WriteConditions")
	}
	return nil
}

func (verifyAs) BeforeCopy(func(any) bool) error   { return nil }
func (verifyAs) BeforeDelete(func(any) bool) error { return nil }
func (verifyAs) BeforeList(func(any) bool) error   { return nil }
func (verifyAs) BeforeSign(func(any) bool) error   { return nil }

func (verifyAs) AttributesCheck(attrs *blob.Attributes) error {
	var gen Generation
	if !attrs.As(&gen) || bson.ObjectID(gen).IsZero() {
		return errors.New("Attributes.As failed for Generation")
	}
	return nil
}

func (verifyAs) ReaderCheck(r *blob.Reader) error {
	var gen Generation
	if !r.As(&gen) || bson.ObjectID(gen).IsZero() {
		return errors.New("Reader.As failed for Generation")
	}
	return nil
}

func (verifyAs) ListObjectCheck(*blob.ListObject) error { return nil }

func newTestClient(t *testing.T, serverURI string) *mongo.Client {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Mongo tests since the Mongo server is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := Dial(serverURI)
	if err != nil {
		t.Fatalf("dialing to %s: %v", serverURI, err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("connecting to %s: %v", serverURI, err)
	}
	return client
}

// TestList checks the listings the conformance tests don't make: without a prefix, with a prefix holding regular
// expression characters, and over several pages with a prefix.
func TestList(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()

	db := client.Database(fmt.Sprintf("%s-list-%d", dbName, time.Now().UnixNano()))
	defer func() { _ = db.Drop(context.Background()) }()
	b, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	keys := []string{"a.b/1", "a.b/2", "a.b/3", "axb/1", "c/1"}
	for _, key := range keys {
		if err := b.WriteAll(ctx, key, []byte(key), nil); err != nil {
			t.Fatalf("writing %s: %v", key, err)
		}
	}

	tests := map[string]struct {
		prefix   string
		pageSize int
		want     []string
	}{
		"no prefix":                      {want: keys},
		"no prefix, several pages":       {pageSize: 2, want: keys},
		"prefix with a regexp character": {prefix: "a.b/", want: []string{"a.b/1", "a.b/2", "a.b/3"}},
		"prefix over several pages":      {prefix: "a.b/", pageSize: 1, want: []string{"a.b/1", "a.b/2", "a.b/3"}},
		"prefix matching no key":         {prefix: "z", want: nil},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var got []string
			opts := &blob.ListOptions{Prefix: tc.prefix}
			if tc.pageSize == 0 {
				iter := b.List(opts)
				for {
					obj, err := iter.Next(ctx)
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatalf("listing: %v", err)
					}
					got = append(got, obj.Key)
				}
			} else {
				token := blob.FirstPageToken
				for {
					objs, next, err := b.ListPage(ctx, token, tc.pageSize, opts)
					if err != nil {
						t.Fatalf("listing a page: %v", err)
					}
					for _, obj := range objs {
						got = append(got, obj.Key)
					}
					if len(next) == 0 {
						break
					}
					token = next
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWriteIfNotExist checks that a write refused because the blob already exists leaves the existing blob untouched,
// whether the refused content is written or not, and whatever its size and content type.
func TestWriteIfNotExist(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()

	db := client.Database(fmt.Sprintf("%s-ifnotexist-%d", dbName, time.Now().UnixNano()))
	defer func() { _ = db.Drop(context.Background()) }()
	b, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	tests := map[string]struct {
		content     []byte
		contentType string
	}{
		"small content with a content type":  {content: []byte("new"), contentType: "text/plain"},
		"small content without content type": {content: []byte("new")},
		"large content without content type": {content: bytes.Repeat([]byte("n"), 1024)},
		"no content with a content type":     {contentType: "text/plain"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			key := "key-" + strings.ReplaceAll(name, " ", "-")
			if err := b.WriteAll(ctx, key, []byte("existing"), nil); err != nil {
				t.Fatalf("writing the existing blob: %v", err)
			}

			w, err := b.NewWriter(ctx, key, &blob.WriterOptions{IfNotExist: true, ContentType: tc.contentType})
			if err != nil {
				t.Fatalf("opening the writer: %v", err)
			}
			_, writeErr := w.Write(tc.content)
			closeErr := w.Close()
			if gcerrors.Code(writeErr) != gcerrors.FailedPrecondition && gcerrors.Code(closeErr) != gcerrors.FailedPrecondition {
				t.Errorf("got the errors %v (Write) and %v (Close), want FailedPrecondition", writeErr, closeErr)
			}

			got, err := b.ReadAll(ctx, key)
			if err != nil {
				t.Fatalf("reading the existing blob: %v", err)
			}
			if string(got) != "existing" {
				t.Errorf("got the content %q, want the existing blob kept", got)
			}
		})
	}
}

// TestWriteCancelled checks that a write aborted by cancelling its context stores no blob, keeps the existing one and
// leaves no chunk without a file, also for a body over the 16 MiB the upload stream buffers before inserting chunks.
func TestWriteCancelled(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()

	db := client.Database(fmt.Sprintf("%s-cancelled-%d", dbName, time.Now().UnixNano()))
	defer func() { _ = db.Drop(context.Background()) }()
	b, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	tests := map[string]struct {
		size     int
		existing bool
	}{
		"small body":                      {size: 1024},
		"body over 16 MiB":                {size: 17 << 20},
		"body over 16 MiB with a blob":    {size: 17 << 20, existing: true},
		"small body with a blob":          {size: 1024, existing: true},
		"body over 32 MiB without a blob": {size: 33 << 20},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			key := "key-" + strings.ReplaceAll(name, " ", "-")
			if tc.existing {
				if err := b.WriteAll(ctx, key, []byte("existing"), nil); err != nil {
					t.Fatalf("writing the existing blob: %v", err)
				}
			}

			writeCtx, cancel := context.WithCancel(ctx)
			w, err := b.NewWriter(writeCtx, key, nil)
			if err != nil {
				t.Fatalf("opening the writer: %v", err)
			}
			if _, err := w.Write(bytes.Repeat([]byte("n"), tc.size)); err != nil {
				t.Fatalf("writing: %v", err)
			}
			cancel()
			if err := w.Close(); err == nil {
				t.Error("got no error closing the cancelled writer")
			}

			got, err := b.ReadAll(ctx, key)
			switch {
			case tc.existing && err != nil:
				t.Fatalf("reading the existing blob: %v", err)
			case tc.existing && string(got) != "existing":
				t.Errorf("got the content %q, want the existing blob kept", got)
			case !tc.existing && gcerrors.Code(err) != gcerrors.NotFound:
				t.Errorf("got the error %v reading the blob, want NotFound", err)
			}
			assertNoOrphanChunks(t, db)
		})
	}
}

// assertNoOrphanChunks fails the test when the bucket has chunks of no file.
func assertNoOrphanChunks(t *testing.T, db *mongo.Database) {
	t.Helper()
	ctx := context.Background()
	cursor, err := db.Collection(bucketName1+".files").Find(ctx, bson.D{})
	if err != nil {
		t.Fatal(err)
	}
	var files []struct {
		ID any `bson:"_id"`
	}
	if err := cursor.All(ctx, &files); err != nil {
		t.Fatal(err)
	}
	fileIDs := bson.A{}
	for _, f := range files {
		fileIDs = append(fileIDs, f.ID)
	}
	n, err := db.Collection(bucketName1+".chunks").CountDocuments(ctx, bson.D{{Key: "files_id", Value: bson.D{{Key: "$nin", Value: fileIDs}}}})
	if err != nil {
		t.Fatal(err)
	}
	if n > 0 {
		t.Errorf("got %d chunks without a file, want none", n)
	}
}

// TestWriteFailed checks that a write the Go CDK aborts without cancelling its context by the caller stores no blob,
// keeps the existing one and leaves no chunk without a file: a ContentMD5 mismatch, and a Write whose flush of 16 MiB
// fails with a transient error (closing the stream would store a blob missing these chunks, and delete the existing
// one).
func TestWriteFailed(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()

	tests := map[string]struct {
		opts          *blob.WriterOptions
		rejectChunks  bool
		wantWriteFail bool
	}{
		"ContentMD5 mismatch": {opts: &blob.WriterOptions{ContentMD5: []byte("0123456789abcdef")}},
		"failed flush":        {rejectChunks: true, wantWriteFail: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db := client.Database(fmt.Sprintf("%s-failed-%d", dbName, time.Now().UnixNano()))
			defer func() { _ = db.Drop(context.Background()) }()
			b, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = b.Close() }()
			if err := b.WriteAll(ctx, "key", []byte("existing"), nil); err != nil {
				t.Fatalf("writing the existing blob: %v", err)
			}
			if tc.rejectChunks {
				// Every new chunk is refused: chunk numbers are never negative.
				cmd := bson.D{{Key: "collMod", Value: bucketName1 + ".chunks"}, {Key: "validator", Value: bson.D{{Key: "n", Value: bson.D{{Key: "$lt", Value: 0}}}}}}
				if err := db.RunCommand(ctx, cmd).Err(); err != nil {
					t.Fatalf("adding the validator: %v", err)
				}
			}

			w, err := b.NewWriter(ctx, "key", tc.opts)
			if err != nil {
				t.Fatalf("opening the writer: %v", err)
			}
			_, writeErr := w.Write(bytes.Repeat([]byte("n"), 17<<20))
			if tc.wantWriteFail && writeErr == nil {
				t.Fatal("got no error writing, want the flush to fail")
			}
			if tc.rejectChunks {
				// The error was transient: the chunks are accepted again when the writer is closed.
				cmd := bson.D{{Key: "collMod", Value: bucketName1 + ".chunks"}, {Key: "validator", Value: bson.D{}}}
				if err := db.RunCommand(ctx, cmd).Err(); err != nil {
					t.Fatalf("removing the validator: %v", err)
				}
			}
			if err := w.Close(); err == nil {
				t.Error("got no error closing the failed writer")
			}

			got, err := b.ReadAll(ctx, "key")
			if err != nil {
				t.Fatalf("reading the existing blob: %v", err)
			}
			if string(got) != "existing" {
				t.Errorf("got %d bytes, want the existing blob kept", len(got))
			}
			assertNoOrphanChunks(t, db)
		})
	}
}

// TestDeleteInterrupted checks that a deletion failing before the chunks of the blob are deleted keeps the blob, so
// that a retry finds it and deletes it, rather than leaving its chunks without a file. MongoDB refuses to delete from a
// view, so replacing the chunks collection with a view of it makes their deletion fail.
func TestDeleteInterrupted(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	db := client.Database(fmt.Sprintf("%s-delete-%d", dbName, time.Now().UnixNano()))
	defer func() { _ = db.Drop(context.Background()) }()
	b, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	if err := b.WriteAll(ctx, "key", []byte("data"), nil); err != nil {
		t.Fatalf("writing the blob: %v", err)
	}
	chunks, aside := bucketName1+".chunks", bucketName1+".chunks-aside"
	rename := func(from, to string) {
		t.Helper()
		cmd := bson.D{{Key: "renameCollection", Value: db.Name() + "." + from}, {Key: "to", Value: db.Name() + "." + to}}
		if err := client.Database("admin").RunCommand(ctx, cmd).Err(); err != nil {
			t.Fatalf("renaming %s to %s: %v", from, to, err)
		}
	}
	rename(chunks, aside)
	if err := db.CreateView(ctx, chunks, aside, mongo.Pipeline{}); err != nil {
		t.Fatalf("creating the view: %v", err)
	}

	if err := b.Delete(ctx, "key"); err == nil {
		t.Fatal("got no error deleting the chunks from a view")
	}

	// The chunks can be deleted again: the chunks collection replaces the view.
	if err := db.Collection(chunks).Drop(ctx); err != nil {
		t.Fatalf("dropping the view: %v", err)
	}
	rename(aside, chunks)
	if exists, err := b.Exists(ctx, "key"); err != nil || !exists {
		t.Fatalf("Exists after the failed deletion = %v, %v, want the blob kept for the retry", exists, err)
	}
	if err := b.Delete(ctx, "key"); err != nil {
		t.Fatalf("retrying the deletion: %v", err)
	}
	if exists, err := b.Exists(ctx, "key"); err != nil || exists {
		t.Errorf("Exists after the retry = %v, %v, want the blob deleted", exists, err)
	}
	assertNoOrphanChunks(t, db)
}

// openTestBucket opens a bucket in a new database, dropped at the end of the test.
func openTestBucket(t *testing.T, client *mongo.Client, name string) (*blob.Bucket, *mongo.Database) {
	t.Helper()
	db := client.Database(fmt.Sprintf("%s-%s-%d", dbName, name, time.Now().UnixNano()))
	t.Cleanup(func() { _ = db.Drop(context.Background()) })
	b, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b, db
}

// ifGeneration returns the options of a write conditional on the generation of the blob.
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

// readGeneration reads the blob, and returns its content and generation.
func readGeneration(t *testing.T, b *blob.Bucket, key string) ([]byte, Generation) {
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
	content, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("reading: %v", err)
	}
	return content, gen
}

// assertFiles fails the test when the bucket doesn't have want file documents for the key, whatever their state.
func assertFiles(t *testing.T, db *mongo.Database, key string, want int64) {
	t.Helper()
	n, err := db.Collection(bucketName1+".files").CountDocuments(context.Background(), bson.D{{Key: "filename", Value: key}})
	if err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Errorf("got %d file documents for %q, want %d", n, key, want)
	}
}

// TestWriteGenerationMatch checks that a write conditional on the generation of a blob succeeds on its current
// generation, and fails with FailedPrecondition, leaving the blob as it is, when the blob was written or deleted since.
func TestWriteGenerationMatch(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, db := openTestBucket(t, client, "generation")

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
			otherKey := key + "-other"
			for _, k := range []string{key, otherKey} {
				if err := b.WriteAll(ctx, k, []byte("existing"), nil); err != nil {
					t.Fatalf("writing %s: %v", k, err)
				}
			}
			_, gen := readGeneration(t, b, key)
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

			if tc.wantContent == "" {
				if exists, err := b.Exists(ctx, key); err != nil || exists {
					t.Errorf("Exists = %v, %v, want the blob kept deleted", exists, err)
				}
				assertFiles(t, db, key, 0)
			} else {
				got, newGen := readGeneration(t, b, key)
				if string(got) != tc.wantContent {
					t.Errorf("got the content %q, want %q", got, tc.wantContent)
				}
				if newGen == gen {
					t.Errorf("got the generation %v read before, want a new one", newGen)
				}
				assertFiles(t, db, key, 1)
			}
			if got, err := b.ReadAll(ctx, otherKey); err != nil || string(got) != "existing" {
				t.Errorf("got the blob %q, %v for the other key, want it kept", got, err)
			}
			assertNoOrphanChunks(t, db)
		})
	}
}

// closeConcurrently closes the writers and calls the other functions at the same time, and returns the errors of the
// writers.
func closeConcurrently(ws []*blob.Writer, others ...func()) []error {
	errs := make([]error, len(ws))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, w := range ws {
		wg.Go(func() {
			<-start
			errs[i] = w.Close()
		})
	}
	for _, f := range others {
		wg.Go(func() {
			<-start
			f()
		})
	}
	close(start)
	wg.Wait()
	return errs
}

// openWriters opens n writers of the key, each writing its number, without closing them: they all pass the check of
// the existing blob when opened, so that their commits race.
func openWriters(t *testing.T, b *blob.Bucket, key string, n int, opts *blob.WriterOptions) []*blob.Writer {
	t.Helper()
	ws := make([]*blob.Writer, n)
	for i := range ws {
		w, err := b.NewWriter(context.Background(), key, opts)
		if err != nil {
			t.Fatalf("opening writer %d: %v", i, err)
		}
		if _, err := fmt.Fprintf(w, "writer %d", i); err != nil {
			t.Fatalf("writing with writer %d: %v", i, err)
		}
		ws[i] = w
	}
	return ws
}

// winners returns the writers whose error is nil, and fails the test for an error other than FailedPrecondition.
func winners(t *testing.T, errs []error) []int {
	t.Helper()
	var ws []int
	for i, err := range errs {
		switch {
		case err == nil:
			ws = append(ws, i)
		case gcerrors.Code(err) != gcerrors.FailedPrecondition:
			t.Errorf("got the error %v from writer %d, want FailedPrecondition", err, i)
		}
	}
	return ws
}

// TestConcurrentConditionalWrites checks that of concurrent writes conditional on the same generation, or IfNotExist,
// exactly one succeeds and the others fail with FailedPrecondition, leaving the blob of the one that succeeded.
func TestConcurrentConditionalWrites(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, db := openTestBucket(t, client, "concurrent")
	const writers, rounds = 8, 5

	tests := map[string]struct {
		existing bool
		opts     func(Generation) *blob.WriterOptions
	}{
		"GenerationMatch": {existing: true, opts: ifGeneration},
		"IfNotExist":      {opts: func(Generation) *blob.WriterOptions { return &blob.WriterOptions{IfNotExist: true} }},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			for round := range rounds {
				key := fmt.Sprintf("%s-%d", name, round)
				var gen Generation
				if tc.existing {
					if err := b.WriteAll(ctx, key, []byte("existing"), nil); err != nil {
						t.Fatal(err)
					}
					_, gen = readGeneration(t, b, key)
				}

				errs := closeConcurrently(openWriters(t, b, key, writers, tc.opts(gen)))

				won := winners(t, errs)
				if len(won) != 1 {
					t.Fatalf("round %d: writers %v succeeded, want exactly one", round, won)
				}
				got, err := b.ReadAll(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				if want := fmt.Sprintf("writer %d", won[0]); string(got) != want {
					t.Errorf("round %d: got the content %q, want %q", round, got, want)
				}
				assertFiles(t, db, key, 1)
				assertNoOrphanChunks(t, db)
			}
		})
	}
}

// TestConcurrentDeleteAndConditionalWrites checks that a blob deleted while writes conditional on its generation
// commit stays deleted: a write committed before the deletion is deleted, and those after it fail.
func TestConcurrentDeleteAndConditionalWrites(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, db := openTestBucket(t, client, "delete-concurrent")
	const writers, rounds = 4, 10

	for round := range rounds {
		key := fmt.Sprintf("key-%d", round)
		if err := b.WriteAll(ctx, key, []byte("existing"), nil); err != nil {
			t.Fatal(err)
		}
		_, gen := readGeneration(t, b, key)

		var deleteErr error
		errs := closeConcurrently(openWriters(t, b, key, writers, ifGeneration(gen)), func() { deleteErr = b.Delete(ctx, key) })

		if deleteErr != nil {
			t.Errorf("round %d: got the error %v deleting, want none", round, deleteErr)
		}
		if won := winners(t, errs); len(won) > 1 {
			t.Errorf("round %d: writers %v succeeded, want one at most", round, won)
		}
		if exists, err := b.Exists(ctx, key); err != nil || exists {
			t.Errorf("round %d: Exists = %v, %v, want the blob deleted", round, exists, err)
		}
		assertFiles(t, db, key, 0)
		assertNoOrphanChunks(t, db)
	}
}

// TestUncommittedVersionsHidden checks that the files of a write that hasn't committed and of a deleted version are
// hidden from the reads and the listings, and that Delete deletes the deleted versions an interrupted call left.
func TestUncommittedVersionsHidden(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, db := openTestBucket(t, client, "hidden")
	if err := b.WriteAll(ctx, "current", []byte("current"), nil); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{statePending, stateDeleted} {
		doc := bson.D{
			{Key: "_id", Value: bson.NewObjectID()},
			{Key: "length", Value: int64(0)},
			{Key: "chunkSize", Value: int32(255 * 1024)},
			{Key: "uploadDate", Value: time.Now()},
			{Key: "filename", Value: state},
			{Key: "metadata", Value: bson.D{{Key: "state", Value: state}}},
		}
		if _, err := db.Collection(bucketName1+".files").InsertOne(ctx, doc); err != nil {
			t.Fatal(err)
		}
	}

	var keys []string
	iter := b.List(nil)
	for {
		obj, err := iter.Next(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		keys = append(keys, obj.Key)
	}
	if !slices.Equal(keys, []string{"current"}) {
		t.Errorf("listed %v, want only the current version", keys)
	}
	for _, key := range []string{statePending, stateDeleted} {
		if _, err := b.Attributes(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
			t.Errorf("got the error %v getting the attributes of %s, want NotFound", err, key)
		}
		if _, err := b.ReadAll(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
			t.Errorf("got the error %v reading %s, want NotFound", err, key)
		}
		if err := b.Delete(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
			t.Errorf("got the error %v deleting %s, want NotFound", err, key)
		}
	}
	// The pending file may be a write about to commit: only the deleted one is deleted.
	assertFiles(t, db, statePending, 1)
	assertFiles(t, db, stateDeleted, 0)
}

// insertFile inserts a GridFS file of the key with a chunk holding the content, and the metadata md, as an older
// driver (state "") or an interrupted write (statePending) leaves it, and returns its ID. It inserts no document in the
// keys collection.
func insertFile(t *testing.T, db *mongo.Database, key, state string, uploadDate time.Time, content string, md map[string]string) bson.ObjectID {
	t.Helper()
	ctx := context.Background()
	metadata := bson.D{
		{Key: "contentType", Value: "text/plain"},
		{Key: "metadata", Value: md},
		{Key: "createTime", Value: uploadDate},
		{Key: "modTime", Value: uploadDate},
		{Key: "eTag", Value: `"1"`},
	}
	if state != "" {
		metadata = append(metadata, bson.E{Key: "state", Value: state})
	}
	id := bson.NewObjectID()
	file := bson.D{
		{Key: "_id", Value: id},
		{Key: "length", Value: int64(len(content))},
		{Key: "chunkSize", Value: int32(255 * 1024)},
		{Key: "uploadDate", Value: uploadDate},
		{Key: "filename", Value: key},
		{Key: "metadata", Value: metadata},
	}
	if _, err := db.Collection(bucketName1+".files").InsertOne(ctx, file); err != nil {
		t.Fatal(err)
	}
	chunk := bson.D{
		{Key: "_id", Value: bson.NewObjectID()},
		{Key: "files_id", Value: id},
		{Key: "n", Value: int32(0)},
		{Key: "data", Value: bson.Binary{Data: []byte(content)}},
	}
	if _, err := db.Collection(bucketName1+".chunks").InsertOne(ctx, chunk); err != nil {
		t.Fatal(err)
	}
	return id
}

// assertChunks fails the test when the file doesn't have want chunks.
func assertChunks(t *testing.T, db *mongo.Database, id bson.ObjectID, want int64) {
	t.Helper()
	n, err := db.Collection(bucketName1+".chunks").CountDocuments(context.Background(), bson.D{{Key: "files_id", Value: id}})
	if err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Errorf("got %d chunks for the file %v, want %d", n, id.Hex(), want)
	}
}

// assertContent fails the test when the blob doesn't have the content.
func assertContent(t *testing.T, b *blob.Bucket, key, want string) {
	t.Helper()
	got, err := b.ReadAll(context.Background(), key)
	if err != nil || string(got) != want {
		t.Errorf("got the blob %q, %v, want %q", got, err, want)
	}
}

// listKeys returns the keys of the bucket.
func listKeys(t *testing.T, b *blob.Bucket) []string {
	t.Helper()
	var keys []string
	iter := b.List(nil)
	for {
		obj, err := iter.Next(context.Background())
		if err == io.EOF {
			return keys
		}
		if err != nil {
			t.Fatalf("listing: %v", err)
		}
		keys = append(keys, obj.Key)
	}
}

// TestLegacyBlobs checks the blobs written by the previous driver, whose files have no state and whose keys have no
// document in the keys collection: they are read, overwritten (conditionally or not), copied and deleted, and the
// newest of two versions is read and both are deleted by the next write.
func TestLegacyBlobs(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, db := openTestBucket(t, client, "legacy")
	md := map[string]string{"k": "v"}
	legacy := func(t *testing.T, key string) Generation {
		return Generation(insertFile(t, db, key, "", time.Now().Add(-time.Minute), "legacy", md))
	}

	t.Run("read", func(t *testing.T) {
		gen := legacy(t, "read")
		content, readGen := readGeneration(t, b, "read")
		if string(content) != "legacy" || readGen != gen {
			t.Errorf("read %q at generation %v, want %q at %v", content, readGen, "legacy", gen)
		}
		attrs, err := b.Attributes(ctx, "read")
		if err != nil {
			t.Fatal(err)
		}
		var attrsGen Generation
		if !attrs.As(&attrsGen) || attrsGen != gen {
			t.Errorf("got the generation %v from the attributes, want %v", attrsGen, gen)
		}
		if !maps.Equal(attrs.Metadata, md) || attrs.ContentType != "text/plain" {
			t.Errorf("got the metadata %v and content type %q, want %v and text/plain", attrs.Metadata, attrs.ContentType, md)
		}
	})
	t.Run("overwrite", func(t *testing.T) {
		legacy(t, "overwrite")
		if err := b.WriteAll(ctx, "overwrite", []byte("new"), nil); err != nil {
			t.Fatal(err)
		}
		assertContent(t, b, "overwrite", "new")
		assertFiles(t, db, "overwrite", 1)
	})
	t.Run("GenerationMatch on the legacy generation", func(t *testing.T) {
		gen := legacy(t, "match")
		if err := b.WriteAll(ctx, "match", []byte("new"), ifGeneration(gen)); err != nil {
			t.Fatal(err)
		}
		assertContent(t, b, "match", "new")
		assertFiles(t, db, "match", 1)
	})
	t.Run("GenerationMatch on a stale generation", func(t *testing.T) {
		legacy(t, "stale")
		err := b.WriteAll(ctx, "stale", []byte("new"), ifGeneration(Generation(bson.NewObjectID())))
		if gcerrors.Code(err) != gcerrors.FailedPrecondition {
			t.Errorf("got the error %v, want FailedPrecondition", err)
		}
		assertContent(t, b, "stale", "legacy")
		assertFiles(t, db, "stale", 1)
	})
	t.Run("IfNotExist", func(t *testing.T) {
		legacy(t, "ifnotexist")
		err := b.WriteAll(ctx, "ifnotexist", []byte("new"), &blob.WriterOptions{IfNotExist: true})
		if gcerrors.Code(err) != gcerrors.FailedPrecondition {
			t.Errorf("got the error %v, want FailedPrecondition", err)
		}
		assertContent(t, b, "ifnotexist", "legacy")
		assertFiles(t, db, "ifnotexist", 1)
	})
	t.Run("Copy", func(t *testing.T) {
		gen := legacy(t, "copy-src")
		if err := b.Copy(ctx, "copy-dst", "copy-src", nil); err != nil {
			t.Fatal(err)
		}
		assertContent(t, b, "copy-dst", "legacy")
		if _, srcGen := readGeneration(t, b, "copy-src"); srcGen != gen {
			t.Errorf("got the source at generation %v, want it unchanged at %v", srcGen, gen)
		}
		assertContent(t, b, "copy-src", "legacy")
	})
	t.Run("Delete", func(t *testing.T) {
		legacy(t, "delete")
		if err := b.Delete(ctx, "delete"); err != nil {
			t.Fatal(err)
		}
		assertFiles(t, db, "delete", 0)
	})
	t.Run("two versions", func(t *testing.T) {
		insertFile(t, db, "two", "", time.Now().Add(-2*time.Minute), "older", md)
		newest := Generation(insertFile(t, db, "two", "", time.Now().Add(-time.Minute), "newest", md))
		if content, gen := readGeneration(t, b, "two"); string(content) != "newest" || gen != newest {
			t.Errorf("read %q at generation %v, want the newest version at %v", content, gen, newest)
		}
		if err := b.WriteAll(ctx, "two", []byte("new"), nil); err != nil {
			t.Fatal(err)
		}
		assertContent(t, b, "two", "new")
		assertFiles(t, db, "two", 1)
	})
	assertNoOrphanChunks(t, db)
}

// TestPendingLeftovers checks that the pending file of an interrupted write doesn't block the later writes of its key,
// stays hidden and kept while young, as it may be a write about to commit, and is deleted by the next write or deletion
// of the key once older than pendingMaxAge.
func TestPendingLeftovers(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, db := openTestBucket(t, client, "leftovers")
	young := func() time.Time { return time.Now() }
	old := func() time.Time { return time.Now().Add(-pendingMaxAge - time.Minute) }

	tests := map[string]struct {
		uploadDate func() time.Time
		existing   bool
		write      func(t *testing.T, key string) error
		wantBlob   bool  // the blob holds "new"
		wantFiles  int64 // with the pending file when kept
		wantKept   bool
	}{
		"young, IfNotExist then conditional writes": {
			wantBlob:   true,
			uploadDate: young,
			write: func(t *testing.T, key string) error {
				if err := b.WriteAll(ctx, key, []byte("first"), &blob.WriterOptions{IfNotExist: true}); err != nil {
					return err
				}
				_, gen := readGeneration(t, b, key)
				if err := b.WriteAll(ctx, key, []byte("second"), ifGeneration(gen)); err != nil {
					return err
				}
				return b.WriteAll(ctx, key, []byte("new"), nil)
			},
			wantFiles: 2,
			wantKept:  true,
		},
		"young, Delete": {
			uploadDate: young,
			existing:   true,
			write:      func(_ *testing.T, key string) error { return b.Delete(ctx, key) },
			wantFiles:  1,
			wantKept:   true,
		},
		"old, plain write": {
			wantBlob:   true,
			uploadDate: old,
			write:      func(_ *testing.T, key string) error { return b.WriteAll(ctx, key, []byte("new"), nil) },
			wantFiles:  1,
		},
		"old, IfNotExist": {
			wantBlob:   true,
			uploadDate: old,
			write: func(_ *testing.T, key string) error {
				return b.WriteAll(ctx, key, []byte("new"), &blob.WriterOptions{IfNotExist: true})
			},
			wantFiles: 1,
		},
		"old, GenerationMatch": {
			wantBlob:   true,
			uploadDate: old,
			existing:   true,
			write: func(t *testing.T, key string) error {
				_, gen := readGeneration(t, b, key)
				return b.WriteAll(ctx, key, []byte("new"), ifGeneration(gen))
			},
			wantFiles: 1,
		},
		"old, Delete": {
			uploadDate: old,
			existing:   true,
			write:      func(_ *testing.T, key string) error { return b.Delete(ctx, key) },
		},
		"old, Delete of a key with only the pending file": {
			uploadDate: old,
			write: func(_ *testing.T, key string) error {
				if err := b.Delete(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
					return fmt.Errorf("got the error %v deleting, want NotFound", err)
				}
				return nil
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			key := strings.ReplaceAll(name, " ", "-")
			if tc.existing {
				if err := b.WriteAll(ctx, key, []byte("existing"), nil); err != nil {
					t.Fatal(err)
				}
			}
			pending := insertFile(t, db, key, statePending, tc.uploadDate(), "pending", nil)

			if err := tc.write(t, key); err != nil {
				t.Fatalf("got the error %v, want none", err)
			}

			if tc.wantBlob {
				assertContent(t, b, key, "new")
			} else if got, err := b.ReadAll(ctx, key); gcerrors.Code(err) != gcerrors.NotFound {
				t.Errorf("got the blob %q, %v, want none", got, err)
			}
			assertFiles(t, db, key, tc.wantFiles)
			if tc.wantKept {
				assertChunks(t, db, pending, 1)
			}
			assertNoOrphanChunks(t, db)
		})
	}
}

// TestGarbageCollectedAfterCancel checks that the version superseded by a write is deleted even when the caller
// cancels its context as soon as the write committed. A command monitor cancels it when the commit transaction ends.
func TestGarbageCollectedAfterCancel(t *testing.T) {
	if !setup.HasDockerTestEnvironment() {
		t.Skip("Skipping Mongo tests since the Mongo server is not available")
	}
	ctx := context.Background()
	var cancelOnCommit atomic.Pointer[context.CancelFunc]
	monitor := &event.CommandMonitor{
		Succeeded: func(_ context.Context, e *event.CommandSucceededEvent) {
			if cancel := cancelOnCommit.Load(); e.CommandName == "commitTransaction" && cancel != nil {
				(*cancel)()
			}
		},
	}
	client, err := mongo.Connect(options.Client().ApplyURI(serverURIV4).SetMonitor(monitor))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	b, db := openTestBucket(t, client, "cancel")
	if err := b.WriteAll(ctx, "key", []byte("existing"), nil); err != nil {
		t.Fatal(err)
	}

	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelOnCommit.Store(&cancel)
	w, err := b.NewWriter(writeCtx, "key", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("new")); err != nil {
		t.Fatal(err)
	}
	_ = w.Close() // The write committed: whether Close reports the cancellation doesn't matter here.
	cancelOnCommit.Store(nil)
	if writeCtx.Err() == nil {
		t.Fatal("the context wasn't cancelled on the commit")
	}

	assertContent(t, b, "key", "new")
	assertFiles(t, db, "key", 1)
	assertNoOrphanChunks(t, db)
}

// TestConcurrentFirstCommits checks that the first concurrent writes of a new bucket, which create its keys collection,
// conflict as the later ones do: of concurrent IfNotExist writes, exactly one succeeds.
func TestConcurrentFirstCommits(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	const writers, rounds = 8, 5

	for round := range rounds {
		b, db := openTestBucket(t, client, fmt.Sprintf("first-commits-%d", round))
		errs := closeConcurrently(openWriters(t, b, "key", writers, &blob.WriterOptions{IfNotExist: true}))
		if won := winners(t, errs); len(won) != 1 {
			t.Errorf("round %d: writers %v succeeded, want exactly one", round, won)
		}

		// Another bucket of the database finds the keys collection created.
		other, err := OpenBucket(db.GridFSBucket(options.GridFSBucket().SetName(bucketName1)))
		if err != nil {
			t.Fatal(err)
		}
		if err := other.WriteAll(context.Background(), "other", []byte("other"), nil); err != nil {
			t.Errorf("round %d: got the error %v writing with another bucket, want none", round, err)
		}
		_ = other.Close()
	}
}

// TestCopy checks that a copy has a generation of its own, is listed and readable with the metadata of the source, and
// leaves the source unchanged.
func TestCopy(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, _ := openTestBucket(t, client, "copy")
	md := map[string]string{"k": "v"}
	if err := b.WriteAll(ctx, "src", []byte("content"), &blob.WriterOptions{Metadata: md, ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	_, srcGen := readGeneration(t, b, "src")

	if err := b.Copy(ctx, "dst", "src", nil); err != nil {
		t.Fatal(err)
	}

	content, dstGen := readGeneration(t, b, "dst")
	if string(content) != "content" {
		t.Errorf("got the copy %q, want %q", content, "content")
	}
	if dstGen == srcGen {
		t.Errorf("got the generation of the source %v for the copy, want one of its own", dstGen)
	}
	attrs, err := b.Attributes(ctx, "dst")
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(attrs.Metadata, md) || attrs.ContentType != "text/plain" {
		t.Errorf("got the metadata %v and content type %q of the copy, want %v and text/plain", attrs.Metadata, attrs.ContentType, md)
	}
	if keys := listKeys(t, b); !slices.Equal(keys, []string{"dst", "src"}) {
		t.Errorf("listed %v, want [dst src]", keys)
	}
	if content, gen := readGeneration(t, b, "src"); string(content) != "content" || gen != srcGen {
		t.Errorf("got the source %q at generation %v, want it unchanged at %v", content, gen, srcGen)
	}
}

// TestMetadata checks that the metadata of a blob is exactly the one written, without the state the driver keeps in
// the GridFS metadata, also with a key named "state".
func TestMetadata(t *testing.T) {
	client := newTestClient(t, serverURIV4)
	defer func() { _ = client.Disconnect(context.Background()) }()
	ctx := context.Background()
	b, _ := openTestBucket(t, client, "metadata")
	md := map[string]string{"state": "user", "k": "v"}
	if err := b.WriteAll(ctx, "key", []byte("content"), &blob.WriterOptions{Metadata: md}); err != nil {
		t.Fatal(err)
	}

	attrs, err := b.Attributes(ctx, "key")
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(attrs.Metadata, md) {
		t.Errorf("got the metadata %v, want %v", attrs.Metadata, md)
	}
	assertContent(t, b, "key", "content")
	if keys := listKeys(t, b); !slices.Equal(keys, []string{"key"}) {
		t.Errorf("listed %v, want [key]", keys)
	}
}
