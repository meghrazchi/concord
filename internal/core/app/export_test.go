package app

// OpenSearch exposes openSearch to the external tests.
var OpenSearch = openSearch

// LoopNames lists the background loops Start would run.
func (c *Core) LoopNames() []string {
	loops := c.loops()
	names := make([]string, 0, len(loops))
	for _, l := range loops {
		names = append(names, l.name)
	}
	return names
}

// WorkloadInterceptors exposes workloadInterceptors to the external tests.
var WorkloadInterceptors = workloadInterceptors
