package geminiinteractions

import (
	"fmt"
	"strings"
)

type thinkingLevelSpec struct {
	hasMinimal bool
	hasLow     bool
	hasMedium  bool
	hasXHigh   bool
}

var (
	minimalHighLevels          = thinkingLevelSpec{hasMinimal: true}
	lowHighLevels              = thinkingLevelSpec{hasLow: true}
	lowMediumHighLevels        = thinkingLevelSpec{hasLow: true, hasMedium: true}
	minimalLowMediumHighLevels = thinkingLevelSpec{hasMinimal: true, hasLow: true, hasMedium: true}
	lowThroughXHighLevels      = thinkingLevelSpec{hasLow: true, hasMedium: true, hasXHigh: true}
)

var xhighGeminiModels = map[string]bool{
	"gemini-4-neon":     true,
	"gemini-4-hydrogen": true,
}

func geminiModelName(slug string) string {
	name := strings.ToLower(normalizedModelSlug(slug))
	if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
		name = name[slash+1:]
	}
	return name
}

func isNonThinkingGeminiModel(slug string) bool {
	name := geminiModelName(slug)
	if strings.Contains(name, "thinking") {
		return false
	}
	return strings.HasPrefix(name, "gemini-1.") ||
		strings.HasPrefix(name, "gemini-2.0") ||
		strings.HasPrefix(name, "gemma") && !strings.HasPrefix(name, "gemma-4")
}

func thinksByDefault(slug string) bool {
	return !strings.HasPrefix(geminiModelName(slug), "gemini-2.5-flash-lite")
}

func thinkingLevelSpecForModel(slug string) thinkingLevelSpec {
	name := geminiModelName(slug)
	hasPrefix := func(prefix string) bool { return strings.HasPrefix(name, prefix) }
	isFlash := strings.Contains(name, "flash")
	isPro := strings.Contains(name, "pro")
	switch {
	case hasPrefix("gemma-4"):
		return minimalHighLevels
	case hasPrefix("gemini-2.5"):
		return lowMediumHighLevels
	case hasPrefix("gemini-4"):
		for xhighModel := range xhighGeminiModels {
			if name == xhighModel || strings.HasPrefix(name, xhighModel+"-") {
				return lowThroughXHighLevels
			}
		}
		return lowMediumHighLevels
	case hasPrefix("gemini-3.1") && isPro,
		hasPrefix("gemini-3.7") && isFlash,
		hasPrefix("gemini-3.8") && isFlash:
		return lowMediumHighLevels
	case hasPrefix("gemini-3") && isPro:
		return lowHighLevels
	case hasPrefix("gemini-3"):
		return minimalLowMediumHighLevels
	default:
		return lowHighLevels
	}
}

func SupportedReasoningEfforts(slug string) []string {
	spec := thinkingLevelSpecForModel(slug)
	efforts := make([]string, 0, 5)
	if spec.hasMinimal {
		efforts = append(efforts, "minimal")
	}
	if spec.hasLow {
		efforts = append(efforts, "low")
	}
	if spec.hasMedium {
		efforts = append(efforts, "medium")
	}
	efforts = append(efforts, "high")
	if spec.hasXHigh {
		efforts = append(efforts, "xhigh")
	}
	return efforts
}

func geminiThinkingLevel(slug, effort string) (string, error) {
	spec := thinkingLevelSpecForModel(slug)
	switch effort {
	case "none", "minimal":
		if spec.hasMinimal {
			return "minimal", nil
		}
		if spec.hasLow {
			return "low", nil
		}
		return "high", nil
	case "low":
		if spec.hasLow {
			return "low", nil
		}
		if spec.hasMinimal {
			return "minimal", nil
		}
		return "high", nil
	case "medium":
		if spec.hasMedium {
			return "medium", nil
		}
		return "high", nil
	case "high":
		return "high", nil
	case "xhigh", "max":
		if spec.hasXHigh {
			return "xhigh", nil
		}
		return "high", nil
	default:
		return "", fmt.Errorf("unsupported gemini-interactions reasoning effort %q", effort)
	}
}
