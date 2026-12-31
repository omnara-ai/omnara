package modelprotocol

import (
	"regexp"
	"strings"
)

var bedrockRuntimeEndpointPattern = regexp.MustCompile(
	`^(?:vpce-[a-z0-9-]+\.)?bedrock-runtime(-fips)?\.([^.]+)\.(?:vpce\.)?amazonaws\.com\.?$`,
)
var bedrockMantleEndpointPattern = regexp.MustCompile(`^bedrock-mantle\.([^.]+)\.api\.aws\.?$`)

type BedrockHost struct {
	Service string
	Region  string
	FIPS    bool
}

func ParseBedrockHost(host string) BedrockHost {
	host = strings.ToLower(host)
	if match := bedrockRuntimeEndpointPattern.FindStringSubmatch(host); match != nil {
		return BedrockHost{Service: "bedrock", Region: match[2], FIPS: match[1] != ""}
	}
	if match := bedrockMantleEndpointPattern.FindStringSubmatch(host); match != nil {
		return BedrockHost{Service: "bedrock-mantle", Region: match[1]}
	}
	return BedrockHost{}
}
