package responses

type displayReview struct {
	original, verbosity bool
}

// CLI 0.180.0. Adding a model to the pinned snapshot alone does not approve
// either preference. Actual values come from the exact model's snapshot.
var displayReviews = map[string]displayReview{
	"gpt-6.3-astra":            {true, true},
	"gpt-6.2-sol":              {true, true},
	"gpt-6.2-astra":            {true, true},
	"gpt-6-astra":              {true, true},
	"gpt-6.1-sol":              {true, true},
	"gpt-6.1-terra":            {true, true},
	"gpt-6-sol":                {true, true},
	"gpt-6-luna":               {true, true},
	"gpt-5.6-sol":              {true, true},
	"gpt-5.6-terra":            {true, true},
	"gpt-5.6-luna":             {true, true},
	"gpt-daybreak-blue-latest": {true, true},
	"gpt-daybreak-red-latest":  {true, true},
	"gpt-5.5":                  {true, true},
}

func (review displayReview) apply(entry, fields map[string]any) {
	if review.original {
		copyCatalogFields(entry, fields, "supports_image_detail_original")
	}
	if review.verbosity {
		copyCatalogFields(entry, fields, "support_verbosity", "default_verbosity")
	}
}
