package geminigeneratecontent

import (
	"fmt"
	"strings"
)

type thinkingLevelSpec struct {
	hasMinimal bool
	hasMedium  bool
	hasXHigh   bool
}

func isGemini25Model(slug string) bool {
	name := strings.ToLower(normalizedModelSlug(slug))
	return strings.HasPrefix(name, "gemini-2.5") || strings.Contains(name, "/gemini-2.5")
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

func needsThoughtSignatureFallback(slug string, supportsReasoning bool) bool {
	if isNonThinkingGeminiModel(slug) || isGemini25Model(slug) {
		return false
	}
	if supportsReasoning {
		return true
	}
	name := strings.ToLower(normalizedModelSlug(slug))
	return strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3") ||
		strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")
}

func thinkingLevelSpecForModel(slug string) thinkingLevelSpec {
	name := strings.ToLower(normalizedModelSlug(slug))
	isGemini3 := strings.HasPrefix(name, "gemini-3") || strings.Contains(name, "/gemini-3")
	isGemini31Pro := (strings.HasPrefix(name, "gemini-3.1") || strings.Contains(name, "/gemini-3.1")) &&
		strings.Contains(name, "pro")
	isGemini3ProOnly := isGemini3 && strings.Contains(name, "pro") && !isGemini31Pro
	isGemini38Flash := (strings.HasPrefix(name, "gemini-3.8") || strings.Contains(name, "/gemini-3.8")) &&
		strings.Contains(name, "flash")
	isGemini4 := strings.HasPrefix(name, "gemini-4") || strings.Contains(name, "/gemini-4")
	isGemini4Neon := isGemini4 && strings.Contains(name, "neon")
	isGemini4CarbonOrHydrogen := isGemini4 && (strings.Contains(name, "carbon") || strings.Contains(name, "hydrogen"))

	switch {
	case isGemini3ProOnly:
		// Gemini 3.0 Pro supports only LOW and HIGH.
		return thinkingLevelSpec{hasMinimal: false, hasMedium: false, hasXHigh: false}
	case isGemini31Pro || isGemini38Flash || isGemini4CarbonOrHydrogen:
		// Gemini 3.1 Pro, Gemini 3.8 Flash, and Gemini 4 Carbon/Hydrogen support LOW, MEDIUM, HIGH.
		return thinkingLevelSpec{hasMinimal: false, hasMedium: true, hasXHigh: false}
	case isGemini3:
		// Gemini 3 / 3.5 Flash support MINIMAL, LOW, MEDIUM, HIGH.
		return thinkingLevelSpec{hasMinimal: true, hasMedium: true, hasXHigh: false}
	case isGemini4Neon:
		// Gemini 4 Neon supports LOW, MEDIUM, HIGH, XHIGH.
		return thinkingLevelSpec{hasMinimal: false, hasMedium: true, hasXHigh: true}
	case isGemini4:
		// Other Gemini 4 models support LOW, MEDIUM, HIGH, XHIGH.
		return thinkingLevelSpec{hasMinimal: false, hasMedium: true, hasXHigh: true}
	default:
		return thinkingLevelSpec{hasMinimal: true, hasMedium: true, hasXHigh: true}
	}
}

// SupportedReasoningEfforts returns the canonical effort values supported by a
// thinking-capable Gemini model slug, shared between discovery and request serialization.
func SupportedReasoningEfforts(slug string) []string {
	name := strings.ToLower(normalizedModelSlug(slug))
	if isGemini25Model(name) {
		if strings.Contains(name, "flash") {
			return []string{"none", "minimal", "low", "medium", "high"}
		}
		return []string{"minimal", "low", "medium", "high", "max"}
	}
	spec := thinkingLevelSpecForModel(name)
	efforts := make([]string, 0, 5)
	if spec.hasMinimal {
		efforts = append(efforts, "minimal")
	}
	efforts = append(efforts, "low")
	if spec.hasMedium {
		efforts = append(efforts, "medium")
	}
	efforts = append(efforts, "high")
	if spec.hasXHigh {
		efforts = append(efforts, "xhigh")
	}
	return efforts
}

func gemini25ThinkingBudget(slug, effort string) (int, error) {
	name := strings.ToLower(normalizedModelSlug(slug))
	isFlash := strings.Contains(name, "flash")
	switch effort {
	case "none":
		if isFlash {
			return 0, nil
		}
		return 1024, nil
	case "minimal":
		return 1024, nil
	case "low":
		return 4096, nil
	case "medium":
		return 12288, nil
	case "high":
		return 24576, nil
	case "xhigh", "max":
		if isFlash {
			return 24576, nil
		}
		return 32768, nil
	default:
		return 0, fmt.Errorf("unsupported gemini-generate-content reasoning effort %q", effort)
	}
}

func geminiThinkingLevel(slug, effort string) (string, error) {
	spec := thinkingLevelSpecForModel(slug)
	switch effort {
	case "none", "minimal":
		if spec.hasMinimal {
			return "MINIMAL", nil
		}
		return "LOW", nil
	case "low":
		return "LOW", nil
	case "medium":
		if spec.hasMedium {
			return "MEDIUM", nil
		}
		return "HIGH", nil
	case "high":
		return "HIGH", nil
	case "xhigh", "max":
		if spec.hasXHigh {
			return "XHIGH", nil
		}
		return "HIGH", nil
	default:
		return "", fmt.Errorf("unsupported gemini-generate-content reasoning effort %q", effort)
	}
}
