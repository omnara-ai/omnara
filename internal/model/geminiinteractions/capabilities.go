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

func isGemma4Model(slug string) bool {
	name := strings.ToLower(normalizedModelSlug(slug))
	return strings.HasPrefix(name, "gemma-4") || strings.Contains(name, "/gemma-4")
}

func isNonThinkingGeminiModel(slug string) bool {
	name := strings.ToLower(normalizedModelSlug(slug))
	if strings.Contains(name, "thinking") {
		return false
	}
	return strings.HasPrefix(name, "gemini-1.") || strings.Contains(name, "/gemini-1.") ||
		strings.HasPrefix(name, "gemini-2.0") || strings.Contains(name, "/gemini-2.0") ||
		isLegacyGemmaModel(name)
}

func isLegacyGemmaModel(lowerName string) bool {
	if !strings.HasPrefix(lowerName, "gemma") && !strings.Contains(lowerName, "/gemma") {
		return false
	}
	return !strings.HasPrefix(lowerName, "gemma-4") && !strings.Contains(lowerName, "/gemma-4")
}

func thinkingLevelSpecForModel(slug string) thinkingLevelSpec {
	name := strings.ToLower(normalizedModelSlug(slug))
	if isGemma4Model(name) {
		return thinkingLevelSpec{hasMinimal: true, hasLow: false, hasMedium: false, hasXHigh: false}
	}
	if strings.HasPrefix(name, "gemini-2.5") || strings.Contains(name, "/gemini-2.5") {
		return thinkingLevelSpec{hasMinimal: false, hasLow: true, hasMedium: true, hasXHigh: false}
	}
	isGemini3 := strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3")
	isGemini31Pro := (strings.HasPrefix(name, "gemini-3.1") || strings.Contains(name, "/gemini-3.1")) &&
		strings.Contains(name, "pro")
	isGemini3ProOnly := isGemini3 && strings.Contains(name, "pro") && !isGemini31Pro
	isGemini38Flash := (strings.HasPrefix(name, "gemini-3.8") || strings.Contains(name, "/gemini-3.8")) &&
		strings.Contains(name, "flash")
	isGemini4 := strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")
	isGemini4Carbon := isGemini4 && strings.Contains(name, "carbon")

	switch {
	case isGemini3ProOnly:
		return thinkingLevelSpec{hasMinimal: false, hasLow: true, hasMedium: false, hasXHigh: false}
	case isGemini31Pro || isGemini38Flash || isGemini4Carbon:
		return thinkingLevelSpec{hasMinimal: false, hasLow: true, hasMedium: true, hasXHigh: false}
	case isGemini3:
		return thinkingLevelSpec{hasMinimal: true, hasLow: true, hasMedium: true, hasXHigh: false}
	case isGemini4:
		return thinkingLevelSpec{hasMinimal: false, hasLow: true, hasMedium: true, hasXHigh: true}
	default:
		return thinkingLevelSpec{hasMinimal: true, hasLow: true, hasMedium: true, hasXHigh: true}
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
		return "low", nil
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
