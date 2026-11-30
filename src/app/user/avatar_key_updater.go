package user

import (
	"context"
	"fmt"

	"github.com/ariesmaulana/ars-kit/src/app/workflow"
)

// avatarKeyUpdater adapts Storage to the workflow package's AvatarKeyUpdater
// seam (BeginTx → LockUserById → UpdateAvatarKey → Commit) so the avatar_upload
// workflow step can swap the new key without the workflow package importing
// user.
type avatarKeyUpdater struct {
	storage Storage
}

// NewAvatarKeyUpdater builds the workflow AvatarKeyUpdater over the user
// storage. Wire it once in main alongside the avatar uploader.
func NewAvatarKeyUpdater(storage Storage) workflow.AvatarKeyUpdater {
	return &avatarKeyUpdater{storage: storage}
}

// SwapAvatarKey writes avatarKey and returns the key it replaced ("" when the
// user had none). The read and the write share one transaction and one row
// lock, so concurrent uploads serialise and each learns the key it actually
// replaced. Without the lock both could report the same old key and one
// uploaded object would be orphaned.
func (a *avatarKeyUpdater) SwapAvatarKey(ctx context.Context, userID int, avatarKey string) (string, error) {
	db, err := a.storage.BeginTx(ctx)
	if err != nil {
		return "", err
	}
	defer db.Rollback()

	user, errType, err := db.LockUserById(ctx, userID)
	if err != nil {
		if errType == ErrTypeNotFound {
			return "", fmt.Errorf("user %d not found: %w", userID, err)
		}
		return "", err
	}

	oldKey := ""
	if user.AvatarKey != nil {
		oldKey = *user.AvatarKey
	}

	if err := db.UpdateAvatarKey(ctx, userID, avatarKey); err != nil {
		return "", err
	}
	if err := db.Commit(); err != nil {
		return "", err
	}
	return oldKey, nil
}
