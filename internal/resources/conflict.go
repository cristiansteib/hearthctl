package resources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// ErrConflict: the object changed since it was read (stale resourceVersion).
var ErrConflict = errors.New("resource changed since it was read")

// VersionedDeleter is implemented by the store returned by NewStore: Delete
// with a resourceVersion precondition ("" = none).
type VersionedDeleter interface {
	DeleteVersion(ctx context.Context, kind, name, resourceVersion string, dryRun bool) (ApplyResult, error)
}

// ResourceVersion is the hash of an object's kind, name and canonical spec
// (decoded value, so comments, key order of the file and styling do not
// count).
func ResourceVersion(o Object) string {
	var spec any
	if o.Spec != nil {
		_ = o.Spec.Decode(&spec)
	}
	b, _ := json.Marshal([]any{o.Kind, NormalizeName(o.Metadata.Name), jsonable(spec)})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Creator is implemented by the store returned by NewStore: Apply that
// fails with ErrConflict when an object already exists (checked inside the
// config lock, so two creators cannot both succeed).
type Creator interface {
	Create(ctx context.Context, objs []Object, dryRun bool) ([]ApplyResult, error)
}
