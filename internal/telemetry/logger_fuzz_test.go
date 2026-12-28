package telemetry_test

import (
	"io"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/stretchr/testify/require"
)

// FuzzNewTelemeterLogsBufferSizes checks that any buffer size values start the logs signal or return
// [telemetry.ErrorInvalidEnvVariable].
func FuzzNewTelemeterLogsBufferSizes(f *testing.F) {
	for _, seed := range []struct {
		queue string
		batch string
	}{
		{queue: "", batch: ""},
		{queue: "1", batch: "1"},
		{queue: "32768", batch: "2048"},
		{queue: "2048", batch: "32768"},
		{queue: "+5", batch: "07"},
		{queue: "0", batch: "1"},
		{queue: "-1", batch: "1"},
		{queue: "262145", batch: "1"},
		{queue: "1", batch: "262145"},
		{queue: "9223372036854775808", batch: "1"},
		{queue: " 1", batch: "1k"},
		{queue: "0x10", batch: "1e3"},
	} {
		f.Add(seed.queue, seed.batch)
	}

	f.Fuzz(func(t *testing.T, queue, batch string) {
		opts := options.NewTerragruntOptions()
		opts.Telemetry.LogsExporter = consoleExporter

		env := map[string]string{
			"OTEL_BLRP_MAX_QUEUE_SIZE":        queue,
			"OTEL_BLRP_MAX_EXPORT_BATCH_SIZE": batch,
		}

		tlm, err := telemetry.NewTelemeter(
			t.Context(), discardLogger(), "terragrunt", "v0.0.0-test", io.Discard, opts.Telemetry,
			env,
		)
		if err != nil {
			var invalid *telemetry.ErrorInvalidEnvVariable

			require.ErrorAs(t, err, &invalid)
			require.Contains(t, env, invalid.Name)
			require.Equal(t, env[invalid.Name], invalid.Value)

			return
		}

		require.NoError(t, tlm.Shutdown(t.Context()))
	})
}
