package adapter

func (c Config) samplingSpec(route Config) map[string]any {
	policy := route.modelPolicy()
	policy["authPath"] = c.callerPath()
	return map[string]any{"model": route.Model, "maxTokens": route.MaxOutputTokens, "headers": route.Headers, "policy": policy}
}
