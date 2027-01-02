package api

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every approval path of the API builds its executor with newExecutor, so a
// run that waits for the queue hold stops waiting when the server stops.
func TestPipelineExecutorGetsTheServerLifetime(t *testing.T) {
	h := NewPipelineHandler(nil, newTestLogger(), &stubRunner{}, nil)
	h.SetLifecycleContext(t.Context())
	got := reflect.ValueOf(h.newExecutor()).Elem().FieldByName("lifetime")
	require.True(t, got.IsValid() && !got.IsNil())
	require.Equal(t, reflect.ValueOf(t.Context()).Pointer(), got.Elem().Pointer())
}
