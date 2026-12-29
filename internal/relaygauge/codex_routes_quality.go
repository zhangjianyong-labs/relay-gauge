package relaygauge

// Annotate the same ordered candidates for the overview and request snapshot.
// Judgments explain the selected channel but never determine its priority.
func chooseCodexRoute(channels []responsesRouteGroup) (responsesRouteGroup, string) {
	var choice responsesRouteGroup
	status := "unavailable"
	for i := range channels {
		c := &channels[i]
		switch {
		case c.Status != "available":
			c.Impact = "技术不可用"
		case len(c.Closures) > 0:
			c.Impact = "质量限制"
			if choice.GroupID == 0 {
				status = "paused"
			}
		case choice.GroupID != 0:
			c.Impact = "备用"
		default:
			c.Impact = "当前首选"
			choice, status = *c, c.Judgment
			if status == "" {
				status = "unreviewed"
			}
		}
	}
	return choice, status
}
