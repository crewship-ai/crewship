package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"path/filepath"

	"github.com/crewship-ai/crewship/cmd/crewship/seeddata"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/memory"
)

// datasetSheetMatches accepts only the unchanged fixture workbook. The server
// keeps a Sheet as its xlsx file, so any edit changes the bytes.
func datasetSheetMatches(snapshot, fixture []byte) bool {
	if len(fixture) == 0 {
		return false
	}
	if bytes.Equal(snapshot, fixture) {
		return true
	}
	// Workspaces seeded before the English example keep the original workbook.
	const legacyQuoteSHA256 = "a772d5f9b2ea8120b9bc75802b1594c066e1e8502a0537938b884bb76040f3a5"
	sum := sha256.Sum256(snapshot)
	return hex.EncodeToString(sum[:]) == legacyQuoteSHA256
}

// Read the current workbook through the human native session. Only publish
// this known demo fixture to the agent, and reuse the server's attachment digest.
func datasetSheetAttachment(ctx context.Context, c *cli.Client, agent, chat string) (string, error) {
	const slug = "cenova-nabidka"
	const base = "/api/v1/pages/" + slug
	craft, _, err := craftReadAdmission(c, slug)
	if err != nil {
		return "", errors.New("cannot open demo workbook for reading")
	}
	var snapshot struct {
		Application string `json:"applicationId" yaml:"applicationId"`
		Bytes       []byte `json:"bytes" yaml:"bytes"`
	}
	if err := teamSeedJSON(craft, "GET", base+"/craft/document", nil, &snapshot); err != nil || snapshot.Application != "gridcraft" || !datasetSheetMatches(snapshot.Bytes, seeddata.ShowcaseFile("sheet/nabidka.xlsx")) {
		return "", errors.New("current workbook differs from the demo fixture")
	}
	var grants pageGrantsJSON
	if err := teamSeedJSON(c, "GET", base+"/grants", nil, &grants); err != nil {
		return "", err
	}
	granted := false
	for _, g := range grants.Grants {
		if g.SubjectType == "agent" && g.SubjectID == agent {
			if !g.Live {
				return "", errors.New("the demo agent's Page grant is inactive")
			}
			granted = true
			break
		}
	}
	if !granted {
		if err := teamSeedJSON(c, "PUT", base+"/grants", pageGrantWriteBody{SubjectType: "agent", Subject: agent, Level: "read"}, nil); err != nil {
			return "", err
		}
	}
	agentPath := "/api/v1/agents/" + url.PathEscape(agent) + "/chats"
	var opened struct {
		ID string `json:"id" yaml:"id"`
	}
	if err := teamSeedJSON(c, "POST", agentPath, map[string]string{"session_id": chat, "origin": "CLI"}, &opened); err != nil || opened.ID != chat {
		return "", errors.New("cannot confirm the workbook chat")
	}
	const filename = "cenova-nabidka.xlsx"
	var attachments []struct{ Filename, Path, SHA256 string }
	if err := teamSeedJSON(c, "GET", agentPath+"/"+chat+"/attachments", nil, &attachments); err != nil {
		return "", err
	}
	sum := sha256.Sum256(snapshot.Bytes)
	for _, f := range attachments {
		if f.Filename == filename && f.SHA256 == hex.EncodeToString(sum[:]) && cleanAttachmentPath(f.Path) != "" {
			return cleanAttachmentPath(f.Path), nil
		}
	}
	dir, err := os.MkdirTemp("", "crewship-demo-sheet-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, filename)
	if err := memory.WriteFileDurable(path, snapshot.Bytes, 0600); err != nil {
		return "", err
	}
	attached, err := uploadChatAttachment(ctx, c, agent, chat, path)
	if err != nil || cleanAttachmentPath(attached.Path) == "" {
		return "", errors.New("cannot upload the verified workbook snapshot")
	}
	return cleanAttachmentPath(attached.Path), nil
}
