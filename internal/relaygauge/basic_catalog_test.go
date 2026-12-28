package relaygauge

import (
	"testing"

	"relaygauge/internal/responses/catalogtest"
)

func checkBasicCLIEfforts(t *testing.T, bin string) {
	for _, tc := range catalogtest.Basic {
		model := tc.Model
		t.Run(model.Slug, func(t *testing.T) {
			t.Parallel()
			t.Run("unset", func(t *testing.T) {
				checkCLIEffort(t, bin, cliEffortCase{catalog: model, want: model.Default})
			})
			for _, level := range catalogtest.Levels {
				t.Run(level.Effort, func(t *testing.T) {
					want := level.Effort
					switch level.Effort {
					case "max":
						// The CLI clamps max to xhigh on this four-level menu.
						if model.Slug == "gpt-5.5" {
							want = "xhigh"
						}
					case "ultra", "persistent":
						want = model.Default
					}
					checkCLIEffort(t, bin, cliEffortCase{catalog: model, effort: level.Effort, want: want})
				})
			}
		})
	}
}
