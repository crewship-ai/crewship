package server

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepeatedErrorIsToldOnce(t *testing.T) {
	a, b := errors.New("a"), errors.New("b")
	var r repeatedError
	require.Equal(t, "a\nb", r.changed(errors.Join(a, b)))
	require.Empty(t, r.changed(errors.Join(b, a)))
	require.Equal(t, "a", r.changed(a))
	require.Empty(t, r.changed(nil))
	require.Equal(t, "a", r.changed(a), "it came back")
}
