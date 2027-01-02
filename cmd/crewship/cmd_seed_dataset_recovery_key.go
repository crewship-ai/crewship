package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/internal/cli"
)

// datasetRecoveryRecipientName is the backup key name the backup incident
// scenario looks for. The server accepts only a key that the calling instance
// administrator registered.
const datasetRecoveryRecipientName = "Demo dispatch recovery"

// datasetEnsureRecoveryRecipient registers the public half of the dataset's
// private recovery identity as the instance backup key that the backup
// incident scenario encrypts to. The private half stays in the seed's private
// state directory. A key of that name already registered by the same
// administrator is left alone, whichever public key it carries.
func datasetEnsureRecoveryRecipient(instance *cli.Client, ws string) (datasetStepResult, error) {
	r := datasetStepResult{Step: "ops.recovery-key", Status: "FAILED"}
	config, err := os.UserConfigDir()
	if err != nil {
		r.Detail = "private state directory unavailable"
		return r, errors.New(r.Step + ": " + r.Detail)
	}
	key := sha256.Sum256([]byte(instance.BaseURL + "\x00" + ws))
	identity, err := opsIdentity(filepath.Join(config, "crewship", "dataset", hex.EncodeToString(key[:16])))
	if err != nil {
		r.Detail = "could not load private dataset recovery key"
		return r, errors.New(r.Step + ": " + r.Detail)
	}
	self := resolveCurrentUserID(instance)
	if self == "" {
		r.Detail = "cannot identify the instance administrator"
		return r, errors.New(r.Step + ": " + r.Detail)
	}
	const path = "/api/v1/admin/instance/backups/recipients"
	var list struct {
		Data []struct {
			ID        string  `json:"id" yaml:"id"`
			Name      string  `json:"name" yaml:"name"`
			PublicKey string  `json:"public_key" yaml:"public_key"`
			CreatedBy *string `json:"created_by" yaml:"created_by"`
		} `json:"data" yaml:"data"`
	}
	if err := opsRequest(instance, "GET", path, nil, &list); err != nil {
		r.Detail = "instance backup keys unavailable"
		return r, errors.New(r.Step + ": " + r.Detail)
	}
	public := opsDataset{identity: identity}.recipient()
	for _, rec := range list.Data {
		if rec.Name == datasetRecoveryRecipientName && rec.CreatedBy != nil && *rec.CreatedBy == self {
			r.Status, r.ID = "EXISTING", rec.ID
			return r, nil
		}
		if rec.PublicKey == public {
			r.Detail = "the dataset recovery key is registered under another name or administrator"
			return r, errors.New(r.Step + ": " + r.Detail)
		}
	}
	var created struct {
		ID string `json:"id" yaml:"id"`
	}
	body := map[string]string{"name": datasetRecoveryRecipientName, "public_key": public, "holder": "crewship seed private state"}
	if err := opsRequest(instance, "POST", path, body, &created); err != nil || created.ID == "" {
		r.Detail = "registering the recovery key was refused"
		return r, errors.New(r.Step + ": " + r.Detail)
	}
	r.Status, r.ID = "CREATED", created.ID
	return r, nil
}
