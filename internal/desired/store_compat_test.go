package desired_test

import (
	"testing"

	"github.com/jxdn/gpucloud-api/api"
	"github.com/jxdn/gpucloud-hub/internal/desired"
	"github.com/jxdn/gpucloud-hub/internal/store"
	"github.com/stretchr/testify/require"
)

// The hub converts store rows with desired.Endpoint(e). This stops compiling
// if the two types drift apart. Only the test imports the store.
func TestStoreEndpointConverts(t *testing.T) {
	e := store.Endpoint{InferenceEndpoint: api.InferenceEndpoint{ID: "ep-abcdefghij"}, Deleting: true}
	d := desired.Endpoint(e)
	require.Equal(t, "ep-abcdefghij", d.ID)
	require.True(t, d.Deleting)
}
