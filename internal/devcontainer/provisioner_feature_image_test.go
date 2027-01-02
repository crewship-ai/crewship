package devcontainer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// A feature image is built on this host and lives in no registry. Looking its
// tag up remotely can only fail; it used to cost a registry round trip on
// every BuildKit provisioning run and logged that the image's freshness was
// unknown.
func TestEnsureImage_LocalFeatureImageSkipsTheRegistry(t *testing.T) {
	t.Parallel()

	ref := FeatureImageTagPrefix + strings.Repeat("a", 64) + "-0123456789ab"
	mock := &covCommitClient{mockCommitClient: &mockCommitClient{existingImages: []string{ref}}}
	var logs bytes.Buffer
	p := NewProvisioner(mock, nil, nil, slog.New(slog.NewTextHandler(&logs, nil)))

	if err := p.ensureImage(context.Background(), ref); err != nil {
		t.Fatalf("ensureImage: %v", err)
	}
	if mock.pullCalls != 0 {
		t.Errorf("a local feature image must not be pulled, got %d pulls", mock.pullCalls)
	}
	if strings.Contains(logs.String(), "freshness unknown") {
		t.Errorf("the registry was consulted for a local feature image:\n%s", logs.String())
	}
}

// Without a local copy the feature image cannot come from anywhere, and the
// caller still has to hear that.
func TestEnsureImage_MissingFeatureImageStillFails(t *testing.T) {
	t.Parallel()

	ref := FeatureImageTagPrefix + strings.Repeat("b", 64) + "-0123456789ab"
	mock := &covCommitClient{mockCommitClient: &mockCommitClient{}, pullErr: errNoSuchFeatureImage}
	p := NewProvisioner(mock, nil, nil, testLogger())

	if err := p.ensureImage(context.Background(), ref); err == nil {
		t.Fatal("a missing feature image must fail")
	}
}

var errNoSuchFeatureImage = errors.New("pull access denied for crewship-feat")
