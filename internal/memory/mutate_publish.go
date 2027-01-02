package memory

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrPublicationUnsupported identifies an explicit refusal before any write.
// Transport failures must leave the intent pending instead.
var ErrPublicationUnsupported = errors.New("memory publication unsupported")

// PublishRootedCAS publishes a host-approved memory edit from the identity
// that can write the mounted tree. It takes the same file lock as local
// mutation tools and compares the exact bytes that the host based its edit on.
func PublishRootedCAS(ctx context.Context, storageRoot, path, expectedSHA string, content []byte) error {
	return PublishRootedCASAuthorized(ctx, storageRoot, path, expectedSHA, content, nil)
}

// PublishRootedCASAuthorized checks authority after all blocking preparation.
func PublishRootedCASAuthorized(ctx context.Context, storageRoot, path, expectedSHA string, content []byte, fence func() error) error {
	if digest, err := hex.DecodeString(expectedSHA); err != nil || len(digest) != 32 {
		return errors.New("invalid expected memory checksum")
	}
	f, err := openRootedMutationFile(storageRoot, path, true)
	if err != nil {
		return err
	}
	defer f.close()
	lock := NewRootFileLock(f.root, f.name+".lock")
	if err := lock.LockContext(ctx); err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	current, err := f.read()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !strings.EqualFold(sha256Hex(current), expectedSHA) {
		return fmt.Errorf("%w: memory changed before container publication", ErrMemoryConflict)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	temp, err := prepareFileDurableRoot(f.root, f.name, content, 0o664, true)
	if err != nil {
		return err
	}
	defer temp.discard()
	if fence != nil {
		if err := fence(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return temp.publish()
}
