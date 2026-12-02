// Copyright 2026 The Go Cloud Development Kit Authors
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

package docstore_test

import (
	"context"
	"testing"

	"gocloud.dev/docstore"
	"gocloud.dev/docstore/driver"
	"gocloud.dev/docstore/memdocstore"
)

// countingCollection counts the actions run through it.
type countingCollection struct {
	driver.Collection
	actions int
}

func (c *countingCollection) RunActions(ctx context.Context, actions []*driver.Action, opts *driver.RunActionsOptions) driver.ActionListError {
	c.actions += len(actions)
	return c.Collection.RunActions(ctx, actions, opts)
}

func TestWrapCollection(t *testing.T) {
	ctx := context.Background()
	coll, err := memdocstore.OpenCollection("_id", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := coll.Close(); err != nil {
			t.Errorf("failed to close: %v", err)
		}
	}()

	counting := &countingCollection{}
	wrapped := docstore.WrapCollection(coll, func(d driver.Collection) driver.Collection {
		counting.Collection = d
		return counting
	})

	if err := wrapped.Put(ctx, map[string]any{"_id": "a", "n": 1}); err != nil {
		t.Fatal(err)
	}
	doc := map[string]any{"_id": "a"}
	if err := coll.Get(ctx, doc); err != nil {
		t.Fatalf("the document written through the wrapped collection isn't in the collection: %v", err)
	}
	if err := wrapped.Get(ctx, map[string]any{"_id": "a"}); err != nil {
		t.Fatal(err)
	}
	if counting.actions != 2 {
		t.Errorf("the wrapped driver ran %d actions, want 2", counting.actions)
	}
}
