package workflow

type TokenUsage struct {
	Input       *int
	Output      *int
	CachedInput *int
	Total       *int
	Estimated   bool
}

func (u TokenUsage) HasKnownCounts() bool {
	return u.Input != nil || u.Output != nil || u.CachedInput != nil || u.Total != nil
}

func MergeTokenUsage(parts ...TokenUsage) TokenUsage {
	if len(parts) == 0 {
		return TokenUsage{}
	}

	inputKnown := true
	outputKnown := true
	cachedInputKnown := true
	totalKnown := true
	var input int
	var output int
	var cachedInput int
	var total int
	var estimated bool

	for index := range parts {
		part := parts[index]
		if part.Input == nil {
			inputKnown = false
		} else {
			input += *part.Input
		}
		if part.Output == nil {
			outputKnown = false
		} else {
			output += *part.Output
		}
		if part.CachedInput == nil {
			cachedInputKnown = false
		} else {
			cachedInput += *part.CachedInput
		}
		if part.Total == nil {
			totalKnown = false
		} else {
			total += *part.Total
		}

		estimated = estimated || part.Estimated && part.HasKnownCounts()
	}

	merged := TokenUsage{Estimated: estimated}
	if inputKnown {
		merged.Input = &input
	}
	if outputKnown {
		merged.Output = &output
	}
	if cachedInputKnown {
		merged.CachedInput = &cachedInput
	}
	if totalKnown {
		merged.Total = &total
	}
	if !merged.HasKnownCounts() {
		merged.Estimated = false
	}

	return merged
}
