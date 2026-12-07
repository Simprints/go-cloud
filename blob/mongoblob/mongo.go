// Package mongoblob provides a blob implementation that stores the blobs in a GridFS bucket of MongoDB. Use
// OpenBucket to construct a *blob.Bucket.
//
// MongoDB must be a replica set: the writes and the deletions commit in transactions.
//
// # Versions
//
// Each write of a blob stores a new GridFS file, hidden from the reads until the write commits. The write commits in
// a transaction, which makes its file the current version of the blob and marks the previous versions deleted; their
// chunks and file documents are deleted after the transaction. The transactions of the writes and deletions of a key
// all update its document in the "<bucket>.keys" collection, so that two of them on the same key conflict: MongoDB
// aborts one, which is retried on the versions the other committed.
//
// A write interrupted between the upload of its file and its commit (e.g. by a crash) leaves its file pending. The
// pending files of a key older than an hour, well above the time a commit can take, are deleted by the next write or
// deletion of the key.
//
// # Conditional writes
//
// The generation of a blob identifies its current version (see Generation). A write can be made conditional on it,
// to rewrite a blob only if it didn't change since it was read: the write fails with gcerrors.FailedPrecondition,
// leaving the blob as it is, when the blob was written or deleted in between. The check and the write are atomic: of
// concurrent writes conditional on the same generation, one succeeds and the others fail. WriterOptions.IfNotExist is
// atomic in the same way.
//
//	r, err := bucket.NewReader(ctx, key, nil)
//	if err != nil {
//		return err
//	}
//	var gen mongoblob.Generation
//	if !r.As(&gen) {
//		return errors.New("not a mongoblob reader")
//	}
//	content, err := io.ReadAll(r)
//	_ = r.Close()
//	if err != nil {
//		return err
//	}
//	err = bucket.WriteAll(ctx, key, update(content), &blob.WriterOptions{
//		BeforeWrite: func(as func(any) bool) error {
//			var conds *mongoblob.WriteConditions
//			if !as(&conds) {
//				return errors.New("not a mongoblob writer")
//			}
//			conds.GenerationMatch = gen
//			return nil
//		},
//	})
//	if gcerrors.Code(err) == gcerrors.FailedPrecondition {
//		// The blob was written or deleted since it was read.
//	}
//
// # As
//
// mongoblob exposes the following types for As:
//   - Bucket: *mongo.GridFSBucket
//   - Error: mongo.CommandError, mongo.BulkWriteError, mongo.BulkWriteException
//   - Reader: Generation
//   - Attributes: Generation
//   - WriterOptions.BeforeWrite: *WriteConditions
package mongoblob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samber/lo"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"gocloud.dev/blob"
	"gocloud.dev/blob/driver"
	"gocloud.dev/gcerrors"
	"gocloud.dev/internal/escape"
	"gocloud.dev/internal/gcerr"
	"gocloud.dev/internal/mongoerr"
)

const defaultPageSize = 1000

var (
	errNotFound       = errors.New("blob not found")
	errNotImplemented = errors.New("not implemented")
)

// Dial returns a new mongoDB client that is connected to the server URI.
func Dial(uri string) (*mongo.Client, error) {
	opts := options.Client().ApplyURI(uri)
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, err
	}
	return client, nil
}

// Generation identifies a version of a blob: the ID of the GridFS file holding it. Each write of a blob stores a new
// file, so the generation changes with each write, also when a deleted blob is written again. Reader.As and
// Attributes.As return the generation of the version read.
type Generation bson.ObjectID

// String returns the hexadecimal form of the generation.
func (g Generation) String() string {
	return bson.ObjectID(g).Hex()
}

// WriteConditions are the preconditions of a write, set from WriterOptions.BeforeWrite (see the package
// documentation).
type WriteConditions struct {
	// GenerationMatch, when not zero, makes the write fail with gcerrors.FailedPrecondition unless the blob exists and
	// its current version is this generation.
	GenerationMatch Generation
}

const (
	// statePending marks the file of a write that hasn't committed: the reads ignore it, and collectGarbage deletes it
	// once older than pendingMaxAge.
	statePending = "pending"
	// stateDeleted marks the file of a version superseded by a write or deleted: the reads ignore it, and its chunks
	// and document are deleted after the transaction (see bucket.collectGarbage).
	stateDeleted = "deleted"
)

// currentVersion is the condition on the files of the current versions of the blobs: neither pending nor deleted.
var currentVersion = bson.E{Key: "metadata.state", Value: bson.D{{Key: "$exists", Value: false}}}

// pendingMaxAge is the age, from its upload date, after which a pending file is a leftover of an interrupted write,
// which collectGarbage deletes. The upload date is set when the upload ends, just before the commit: an hour is well
// above the time the commit transaction can take (WithTransaction gives up after 120 s).
const pendingMaxAge = time.Hour

// garbageTimeout is the time given to delete the files of a key marked deleted.
const garbageTimeout = 30 * time.Second

// namespaceExists is the code of the error of creating a collection that exists.
const namespaceExists = 48

type bucket struct {
	bucket *mongo.GridFSBucket
	// keys holds a document per key, updated by the transactions of the writes and deletions of the key so that they
	// conflict (see the package documentation).
	keys *mongo.Collection
	// keysCreated is set once keys is known to exist: it is created outside the transactions, as concurrent
	// transactions creating it implicitly could fail.
	keysCreated atomic.Bool

	// firstUploadMu serialises the uploads until one has started (firstUploadDone): the first upload of a
	// mongo.GridFSBucket creates its indexes and then sets a field of the bucket without synchronisation
	// (GridFSBucket.checkFirstWrite), so concurrent first uploads were a data race.
	firstUploadMu   sync.Mutex
	firstUploadDone atomic.Bool
}

// startUpload calls start, which starts an upload of the GridFS bucket, serialised with the other uploads until one
// has started.
func (b *bucket) startUpload(start func() error) error {
	if !b.firstUploadDone.Load() {
		b.firstUploadMu.Lock()
		if !b.firstUploadDone.Load() {
			defer b.firstUploadMu.Unlock()
			if err := start(); err != nil {
				return err
			}
			b.firstUploadDone.Store(true)
			return nil
		}
		b.firstUploadMu.Unlock()
	}
	return start()
}

func newBucket(b *mongo.GridFSBucket) *bucket {
	files := b.GetFilesCollection()
	name := strings.TrimSuffix(files.Name(), ".files")
	return &bucket{bucket: b, keys: files.Database().Collection(name + ".keys")}
}

// OpenBucket opens a MongoDB bucket for use with Blob.
func OpenBucket(mongoBucket *mongo.GridFSBucket) (*blob.Bucket, error) {
	b := newBucket(mongoBucket)
	return blob.NewBucket(b), nil
}

// IsTransient reports whether err, or an error it wraps, is a transient error of MongoDB: a network error, no server
// selected in time, or an error of a replica set changing its primary or of a node shutting down. The Go CDK has no
// error code for it (gcerrors.Code returns Unknown), so callers use IsTransient to retry or report the error as
// temporary.
func IsTransient(err error) bool {
	return mongoerr.IsTransient(err)
}

func (b *bucket) ErrorCode(err error) gcerrors.ErrorCode {
	var g *gcerr.Error
	if errors.As(err, &g) {
		return g.Code
	}
	if errors.Is(err, errNotFound) {
		return gcerrors.NotFound
	}
	if errors.Is(err, errNotImplemented) {
		return gcerrors.Unimplemented
	}
	return gcerrors.Unknown
}

// As implements driver.As.
func (b *bucket) As(i any) bool {
	p, ok := i.(**mongo.GridFSBucket)
	if !ok {
		return false
	}
	*p = b.bucket
	return true
}

// ErrorAs implements driver.Bucket.ErrorAs
func (b *bucket) ErrorAs(err error, a any) bool {
	switch e := err.(type) {
	case mongo.CommandError:
		if p, ok := a.(*mongo.CommandError); ok {
			*p = e
			return true
		}
	case mongo.BulkWriteError:
		if p, ok := a.(*mongo.BulkWriteError); ok {
			*p = e
			return true
		}
	case mongo.BulkWriteException:
		if p, ok := a.(*mongo.BulkWriteException); ok {
			*p = e
			return true
		}
	}
	return false
}

func (b *bucket) Attributes(ctx context.Context, key string) (*driver.Attributes, error) {
	docs, err := b.getDocuments(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, errNotFound
	}
	return docs[0].driverAttributes(), nil
}

func (b *bucket) ListPaged(ctx context.Context, opts *driver.ListOptions) (*driver.ListPage, error) {
	// The conditions on the file name are in a single document: two "filename" keys in the filter wouldn't both apply.
	var nameConditions bson.D
	if opts.Prefix != "" {
		nameConditions = append(nameConditions, bson.E{Key: "$regex", Value: "^" + regexp.QuoteMeta(opts.Prefix)})
	}
	pageSize := int32(opts.PageSize)
	if pageSize == 0 {
		pageSize = defaultPageSize
	}
	// We take an additional element to check if it's the last page or not
	pageSize++

	if len(opts.PageToken) > 0 {
		nameConditions = append(nameConditions, bson.E{Key: "$gt", Value: string(opts.PageToken)})
	}
	filter := bson.D{currentVersion}
	if len(nameConditions) > 0 {
		filter = append(filter, bson.E{Key: "filename", Value: nameConditions})
	}
	findOptions := options.GridFSFind().SetSort(bson.D{{Key: "filename", Value: 1}, {Key: "uploadDate", Value: -1}}).SetLimit(pageSize)
	cursor, err := b.bucket.Find(ctx, filter, findOptions)
	if err != nil {
		return nil, err
	}
	var gridFsFiles []gridFSFile
	if err := cursor.All(ctx, &gridFsFiles); err != nil {
		return nil, err
	}

	if len(gridFsFiles) == 0 {
		return &driver.ListPage{Objects: nil}, nil
	}
	// We check if it's the last page
	isLastPage := len(gridFsFiles) < int(pageSize)

	if !isLastPage {
		// Only for the non latest page we resize to the actual page size
		gridFsFiles = gridFsFiles[:len(gridFsFiles)-1]
		// For the latest objects we need to ensure we have all the versions of a given objects in the page.
		docs, err := b.getDocuments(ctx, gridFsFiles[len(gridFsFiles)-1].Name)
		if err != nil {
			return nil, err
		}
		nonExistingDocs := lo.Filter(docs, func(f1 gridFSFile, _ int) bool {
			return !lo.ContainsBy(gridFsFiles, func(f2 gridFSFile) bool { return f2.ID == f1.ID })
		})
		gridFsFiles = append(gridFsFiles, nonExistingDocs...)
	}

	// If opts.Delimiter != "", lastPrefix contains the last "directory" key we
	// added. It is used to avoid adding it again; all files in this "directory"
	// are collapsed to the single directory entry.
	var lastPrefix string
	if opts.Delimiter != "" && len(opts.PageToken) > 0 {
		keyWithoutPrefix := string(opts.PageToken)[len(opts.Prefix):]
		if idx := strings.Index(keyWithoutPrefix, opts.Delimiter); idx != -1 {
			lastPrefix = opts.Prefix + keyWithoutPrefix[0:idx+len(opts.Delimiter)]
		}
	}
	objs := make([]*driver.ListObject, 0, len(gridFsFiles))
	seen := make(map[string]bool)
	for _, file := range gridFsFiles {
		if seen[file.Name] {
			continue
		}
		obj := &driver.ListObject{
			Key:     file.Name,
			ModTime: file.Metadata.ModTime,
			Size:    file.Length,
		}
		// If using Delimiter, collapse "directories".
		if opts.Delimiter != "" {
			// Strip the prefix, which may contain Delimiter.
			keyWithoutPrefix := file.Name[len(opts.Prefix):]
			// See if the key still contains Delimiter.
			// If no, it's a file, and we just include it.
			// If yes, it's a file in a "subdirectory" and we want to collapse
			// all files in that "subdirectory" into a single "directory" result.
			if idx := strings.Index(keyWithoutPrefix, opts.Delimiter); idx != -1 {
				prefix := opts.Prefix + keyWithoutPrefix[0:idx+len(opts.Delimiter)]
				// We've already included this "directory"; don't add it.
				if prefix == lastPrefix {
					continue
				}
				// Update the object to be a "directory".
				obj = &driver.ListObject{
					Key:   prefix,
					IsDir: true,
				}
				lastPrefix = prefix
			}
		}
		objs = append(objs, obj)
		seen[file.Name] = true
	}

	var nextPageToken []byte
	if !isLastPage {
		nextPageToken = []byte(gridFsFiles[len(gridFsFiles)-1].Name)
	}
	return &driver.ListPage{
		Objects:       objs,
		NextPageToken: nextPageToken,
	}, nil
}

func (b *bucket) NewRangeReader(ctx context.Context, key string, offset, length int64, _ *driver.ReaderOptions) (driver.Reader, error) {
	docs, err := b.getDocuments(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return nil, errNotFound
	}
	d, err := b.bucket.OpenDownloadStream(ctx, docs[0].ID)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if _, err := d.Skip(offset); err != nil {
			return nil, err
		}
	}
	var ior io.Reader = d
	if length >= 0 {
		ior = io.LimitReader(d, length)
	}
	return &reader{
		r:          ior,
		raw:        d,
		generation: Generation(docs[0].ID),
		attrs: driver.ReaderAttributes{
			ContentType: docs[0].Metadata.ContentType,
			ModTime:     docs[0].Metadata.ModTime,
			Size:        docs[0].Length,
		},
	}, nil
}

type reader struct {
	r          io.Reader
	raw        *mongo.GridFSDownloadStream
	generation Generation
	attrs      driver.ReaderAttributes
}

func (r *reader) Read(p []byte) (int, error) {
	return r.r.Read(p)
}

func (r *reader) Close() error {
	return r.raw.Close()
}

func (r *reader) Attributes() *driver.ReaderAttributes {
	return &r.attrs
}

// As implements driver.Reader.As: it sets a *Generation to the generation of the version read.
func (r *reader) As(i any) bool {
	p, ok := i.(*Generation)
	if !ok {
		return false
	}
	*p = r.generation
	return true
}

func (b *bucket) NewTypedWriter(ctx context.Context, key, contentType string, opts *driver.WriterOptions) (driver.Writer, error) {
	if key == "" {
		return nil, errors.New("invalid key (empty string)")
	}
	var conditions WriteConditions
	if opts.BeforeWrite != nil {
		asFunc := func(i any) bool {
			p, ok := i.(**WriteConditions)
			if !ok {
				return false
			}
			*p = &conditions
			return true
		}
		if err := opts.BeforeWrite(asFunc); err != nil {
			return nil, err
		}
	}
	docs, err := b.getDocuments(ctx, key)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	createTime := now
	if len(docs) > 0 {
		createTime = docs[0].Metadata.CreateTime
	}
	md := make(map[string]string, len(opts.Metadata))
	for k, v := range opts.Metadata {
		k = escape.HexEscape(k, func(runes []rune, i int) bool {
			c := runes[i]
			return c <= 16
		})
		md[k] = v
	}
	attrs := attributes{
		CacheControl:       opts.CacheControl,
		ContentDisposition: opts.ContentDisposition,
		ContentEncoding:    opts.ContentEncoding,
		ContentLanguage:    opts.ContentLanguage,
		ContentType:        contentType,
		Metadata:           md,
		CreateTime:         createTime,
		ModTime:            now,
		ETag:               fmt.Sprintf("\"%d\"", now.UnixNano()),
		State:              statePending,
	}
	fileID := bson.NewObjectID()
	var stream *mongo.GridFSUploadStream
	err = b.startUpload(func() (err error) {
		stream, err = b.bucket.OpenUploadStreamWithID(ctx, fileID, key, options.GridFSUpload().SetMetadata(attrs))
		return err
	})
	if err != nil {
		return nil, err
	}
	return &writer{
		b:            b,
		w:            stream,
		fileID:       fileID,
		existingDocs: docs,
		ctx:          ctx,
		ifNotExist:   opts.IfNotExist,
		conditions:   conditions,
		key:          key,
	}, nil
}

type writer struct {
	w      *mongo.GridFSUploadStream
	fileID bson.ObjectID
	// existingDocs are the current versions when the writer was opened, to fail early on the preconditions: the
	// commit checks them again.
	existingDocs []gridFSFile
	b            *bucket
	ctx          context.Context
	ifNotExist   bool
	conditions   WriteConditions
	key          string
	// writeErr is the first error of Write: the upload stream doesn't roll back a failed flush, so closing it would
	// store a blob missing a part of its content.
	writeErr error
}

func (w *writer) Write(p []byte) (n int, err error) {
	if err := w.checkConditions(w.existingDocs); err != nil {
		return 0, err
	}
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	n, err = w.w.Write(p)
	if err != nil {
		w.writeErr = err
	}
	return n, err
}

// checkConditions returns a FailedPrecondition error when the current versions of the blob, newest first, don't meet
// the preconditions of the write: IfNotExist and WriteConditions.GenerationMatch.
func (w *writer) checkConditions(docs []gridFSFile) error {
	if w.ifNotExist && len(docs) > 0 {
		err := fmt.Errorf("a blob already exists for key %q", w.key)
		return gcerr.New(gcerrors.FailedPrecondition, err, 1, "IfNotExist precondition failed")
	}
	gen := w.conditions.GenerationMatch
	if !bson.ObjectID(gen).IsZero() && (len(docs) == 0 || docs[0].ID != bson.ObjectID(gen)) {
		err := fmt.Errorf("the blob of key %q isn't at generation %v", w.key, gen)
		return gcerr.New(gcerrors.FailedPrecondition, err, 1, "GenerationMatch precondition failed")
	}
	return nil
}

func (w *writer) Close() error {
	// The preconditions are checked here too, as Close is called even after Write failed on them, or without any Write
	// for an empty blob: there is no need to store a file the commit would refuse.
	if err := w.checkConditions(w.existingDocs); err != nil {
		_ = w.w.Abort()
		return err
	}
	// Cancelling the context of the writer is how the Go CDK aborts a write: closing the stream would fail, leaving the
	// chunks already inserted without a file.
	if err := w.ctx.Err(); err != nil {
		w.abort()
		return err
	}
	// After a failed Write (e.g. a network error while flushing 16 MiB), the stream has counted the chunks it failed to
	// insert: closing it would store a blob with the wrong length and missing chunks, and delete the existing one.
	if w.writeErr != nil {
		w.abort()
		return w.writeErr
	}
	// Closing the stream inserts the file document, pending: the reads ignore it until the commit.
	if err := w.w.Close(); err != nil {
		w.b.discard(w.ctx, w.key, w.fileID)
		return err
	}
	if err := w.b.commit(w.ctx, w.key, w.fileID, w.checkConditions); err != nil {
		w.b.discard(w.ctx, w.key, w.fileID)
		return err
	}
	w.b.collectGarbage(w.ctx, w.key)
	return nil
}

// abortTimeout is the time given to delete the chunks of an aborted upload.
const abortTimeout = 30 * time.Second

// abort aborts the upload stream, deleting the chunks it already inserted (one series per 16 MiB written). It does what
// GridFSUploadStream.Abort does, with a context that isn't cancelled: Abort deletes the chunks with the context of the
// stream, the one cancelled to abort the write, so they stayed.
func (w *writer) abort() {
	// Abort releases the resources of the stream; its deletion of the chunks fails with the cancelled context.
	_ = w.w.Abort()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), abortTimeout)
	defer cancel()
	if _, err := w.b.bucket.GetChunksCollection().DeleteMany(ctx, bson.D{{Key: "files_id", Value: w.fileID}}); err != nil {
		log.Printf("failed to delete the chunks of the aborted upload of blob %q: %v", w.key, err)
	}
}

func (b *bucket) Copy(ctx context.Context, dstKey, srcKey string, _ *driver.CopyOptions) error {
	docs, err := b.getDocuments(ctx, srcKey)
	if err != nil {
		return err
	}
	if len(docs) == 0 {
		return errNotFound
	}
	d, err := b.bucket.OpenDownloadStream(ctx, docs[0].ID)
	if err != nil {
		return err
	}
	attrs := docs[0].Metadata
	attrs.CreateTime = time.Now()
	attrs.ModTime = time.Now()
	attrs.State = statePending
	fileID := bson.NewObjectID()
	err = b.startUpload(func() error {
		return b.bucket.UploadFromStreamWithID(ctx, fileID, dstKey, d, options.GridFSUpload().SetMetadata(attrs))
	})
	if err == nil {
		err = b.commit(ctx, dstKey, fileID, nil)
	}
	if err != nil {
		b.discard(ctx, dstKey, fileID)
		return err
	}
	b.collectGarbage(ctx, dstKey)
	return nil
}

func (b *bucket) Delete(ctx context.Context, key string, opts *driver.DeleteOptions) error {
	if opts.BeforeDelete != nil {
		// mongoblob exposes no driver-specific delete type; the hook is still
		// invoked exactly once so portable callers behave consistently.
		if err := opts.BeforeDelete(func(any) bool { return false }); err != nil {
			return err
		}
	}
	docs, err := b.getDocuments(ctx, key)
	if err != nil {
		return err
	}
	if len(docs) == 0 {
		// The files of an interrupted deletion are deleted when it is retried.
		b.collectGarbage(ctx, key)
		return errNotFound
	}
	// The chunks are deleted before the file documents are marked deleted: a deletion interrupted before they are all
	// deleted (e.g. by a transient error) keeps the blob, so that a retry finds it and deletes it.
	for _, doc := range docs {
		if _, err := b.bucket.GetChunksCollection().DeleteMany(ctx, bson.D{{Key: "files_id", Value: doc.ID}}); err != nil {
			return err
		}
	}
	// The transaction marks deleted the current versions it reads, including one a write committed since docs were
	// read, whose chunks collectGarbage deletes.
	err = b.inTransaction(ctx, func(ctx context.Context) error {
		if _, err := b.keys.DeleteOne(ctx, bson.D{{Key: "_id", Value: key}}); err != nil {
			return err
		}
		docs, err := b.getDocuments(ctx, key)
		if err != nil {
			return err
		}
		return b.markDeleted(ctx, docs)
	})
	if err != nil {
		return err
	}
	b.collectGarbage(ctx, key)
	return nil
}

// commit makes the pending file of a write the current version of its blob, if check (when not nil) accepts the
// current versions, newest first, and marks these deleted. The transaction updates the document of the key in the keys
// collection: two writes of the key conflict, and MongoDB retries the one that loses with the versions the other
// committed, so that check and the update are atomic.
func (b *bucket) commit(ctx context.Context, key string, fileID bson.ObjectID, check func([]gridFSFile) error) error {
	if err := b.createKeys(ctx); err != nil {
		return err
	}
	return b.inTransaction(ctx, func(ctx context.Context) error {
		update := bson.D{{Key: "$inc", Value: bson.D{{Key: "writes", Value: 1}}}}
		if _, err := b.keys.UpdateOne(ctx, bson.D{{Key: "_id", Value: key}}, update, options.UpdateOne().SetUpsert(true)); err != nil {
			return err
		}
		docs, err := b.getDocuments(ctx, key)
		if err != nil {
			return err
		}
		if check != nil {
			if err := check(docs); err != nil {
				return err
			}
		}
		filter := bson.D{{Key: "_id", Value: fileID}, {Key: "metadata.state", Value: statePending}}
		update = bson.D{{Key: "$unset", Value: bson.D{{Key: "metadata.state", Value: ""}}}}
		res, err := b.bucket.GetFilesCollection().UpdateOne(ctx, filter, update)
		if err != nil {
			return err
		}
		if res.MatchedCount == 0 {
			return fmt.Errorf("the file %v of the write of blob %q was discarded", fileID.Hex(), key)
		}
		return b.markDeleted(ctx, docs)
	})
}

// createKeys creates the keys collection if it doesn't exist, outside the transactions: the concurrent first commits
// of a bucket would otherwise all create it implicitly, in their transactions.
func (b *bucket) createKeys(ctx context.Context) error {
	if b.keysCreated.Load() {
		return nil
	}
	err := b.keys.Database().CreateCollection(ctx, b.keys.Name())
	var cmdErr mongo.CommandError
	if err != nil && !(errors.As(err, &cmdErr) && cmdErr.Code == namespaceExists) {
		return err
	}
	b.keysCreated.Store(true)
	return nil
}

// markDeleted marks the files deleted, for collectGarbage.
func (b *bucket) markDeleted(ctx context.Context, docs []gridFSFile) error {
	if len(docs) == 0 {
		return nil
	}
	ids := make(bson.A, 0, len(docs))
	for _, doc := range docs {
		ids = append(ids, doc.ID)
	}
	filter := bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}}
	update := bson.D{{Key: "$set", Value: bson.D{{Key: "metadata.state", Value: stateDeleted}}}}
	_, err := b.bucket.GetFilesCollection().UpdateMany(ctx, filter, update)
	return err
}

// inTransaction runs fn in a transaction, retried while it conflicts with another one.
func (b *bucket) inTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	sess, err := b.keys.Database().Client().StartSession()
	if err != nil {
		return err
	}
	defer sess.EndSession(context.WithoutCancel(ctx))
	_, err = sess.WithTransaction(ctx, func(ctx context.Context) (any, error) {
		return nil, fn(ctx)
	})
	return err
}

// discard deletes the file of a write that failed to commit, logging the errors.
func (b *bucket) discard(ctx context.Context, key string, fileID bson.ObjectID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	if err := b.deletePending(ctx, fileID); err != nil {
		log.Printf("failed to delete the file of the failed write of blob %q: %v", key, err)
	}
}

// deletePending deletes a pending file. The file document is only deleted while pending, which it stays unless the
// commit succeeded (e.g. it failed on a network error after the commit): a commit is then refused on the deleted
// document. The chunks are deleted when no document is left for them.
func (b *bucket) deletePending(ctx context.Context, fileID bson.ObjectID) error {
	files := b.bucket.GetFilesCollection()
	if _, err := files.DeleteOne(ctx, bson.D{{Key: "_id", Value: fileID}, {Key: "metadata.state", Value: statePending}}); err != nil {
		return err
	}
	n, err := files.CountDocuments(ctx, bson.D{{Key: "_id", Value: fileID}})
	if err != nil || n > 0 {
		return err
	}
	_, err = b.bucket.GetChunksCollection().DeleteMany(ctx, bson.D{{Key: "files_id", Value: fileID}})
	return err
}

// collectGarbage deletes the files of the key marked deleted: the versions superseded by a write or deleted, including
// those of an interrupted call. It also deletes the pending files older than pendingMaxAge, left by interrupted writes.
// It runs with a context that isn't cancelled, as the caller's may be once the commit returned. It only logs the
// errors: the next write or deletion of the key deletes the files left.
func (b *bucket) collectGarbage(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), garbageTimeout)
	defer cancel()
	filter := bson.D{
		{Key: "filename", Value: key},
		{Key: "$or", Value: bson.A{
			bson.D{{Key: "metadata.state", Value: stateDeleted}},
			bson.D{
				{Key: "metadata.state", Value: statePending},
				{Key: "uploadDate", Value: bson.D{{Key: "$lt", Value: time.Now().Add(-pendingMaxAge)}}},
			},
		}},
	}
	cursor, err := b.bucket.Find(ctx, filter)
	if err != nil {
		log.Printf("failed to find the deleted versions of blob %q: %v", key, err)
		return
	}
	var files []gridFSFile
	if err := cursor.All(ctx, &files); err != nil {
		log.Printf("failed to find the deleted versions of blob %q: %v", key, err)
		return
	}
	for _, f := range files {
		deleteFile := b.deleteFile
		if f.Metadata.State == statePending {
			deleteFile = b.deletePending
		}
		if err := deleteFile(ctx, f.ID); err != nil {
			log.Printf("failed to delete the file %v (%s) of blob %q: %v", f.ID.Hex(), f.Metadata.State, key, err)
		}
	}
}

// deleteFile deletes the chunks of the GridFS file, then its document, so that an interrupted deletion leaves no chunks
// without a document, to find them again.
func (b *bucket) deleteFile(ctx context.Context, id bson.ObjectID) error {
	if _, err := b.bucket.GetChunksCollection().DeleteMany(ctx, bson.D{{Key: "files_id", Value: id}}); err != nil {
		return err
	}
	_, err := b.bucket.GetFilesCollection().DeleteOne(ctx, bson.D{{Key: "_id", Value: id}})
	return err
}

// getDocuments returns the files of the current versions of the blob, newest first: several when an older driver
// didn't delete the previous versions.
func (b *bucket) getDocuments(ctx context.Context, key string) ([]gridFSFile, error) {
	cursor, err := b.bucket.Find(ctx, bson.D{{Key: "filename", Value: key}, currentVersion})
	if err != nil {
		return nil, err
	}
	var files []gridFSFile
	if err := cursor.All(ctx, &files); err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].UploadDate.After(files[j].UploadDate) })
	return files, nil
}

func (b *bucket) SignedURL(ctx context.Context, key string, opts *driver.SignedURLOptions) (string, error) {
	return "", errNotImplemented
}

// Close implements driver.Bucket.Close.
func (b *bucket) Close() error {
	return nil
}

type gridFSFile struct {
	ID         bson.ObjectID `bson:"_id"`
	Name       string        `bson:"filename"`
	Length     int64         `bson:"length"`
	UploadDate time.Time     `bson:"uploadDate"`
	Metadata   attributes    `bson:"metadata"`
}

func (f gridFSFile) driverAttributes() *driver.Attributes {
	md := make(map[string]string, len(f.Metadata.Metadata))
	for k, v := range f.Metadata.Metadata {
		md[escape.HexUnescape(k)] = v
	}
	return &driver.Attributes{
		AsFunc: func(i any) bool {
			p, ok := i.(*Generation)
			if !ok {
				return false
			}
			*p = Generation(f.ID)
			return true
		},
		CacheControl:       f.Metadata.CacheControl,
		ContentDisposition: f.Metadata.ContentDisposition,
		ContentEncoding:    f.Metadata.ContentEncoding,
		ContentLanguage:    f.Metadata.ContentLanguage,
		ContentType:        f.Metadata.ContentType,
		Metadata:           md,
		CreateTime:         f.Metadata.CreateTime,
		ModTime:            f.Metadata.ModTime,
		Size:               f.Length,
		ETag:               f.Metadata.ETag,
	}
}

type attributes struct {
	CacheControl       string            `bson:"cacheControl"`
	ContentDisposition string            `bson:"contentDisposition"`
	ContentEncoding    string            `bson:"contentEncoding"`
	ContentLanguage    string            `bson:"contentLanguage"`
	ContentType        string            `bson:"contentType"`
	Metadata           map[string]string `bson:"metadata"`
	CreateTime         time.Time         `bson:"createTime"`
	ModTime            time.Time         `bson:"modTime"`
	ETag               string            `bson:"eTag"`
	// State is statePending or stateDeleted, and empty for the current version of a blob.
	State string `bson:"state,omitempty"`
}
