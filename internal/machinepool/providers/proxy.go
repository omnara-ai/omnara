package providers

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
)

func ParseProxyLogin(what, username, passwordSecretID string, tls bool) (uuid.UUID, error) {
	if (username == "") != (passwordSecretID == "") {
		return uuid.Nil, fmt.Errorf("%s username and password_secret_id must be set together", what)
	}
	if passwordSecretID == "" {
		return uuid.Nil, nil
	}
	if !tls {
		return uuid.Nil, fmt.Errorf("%s must use TLS when it has a password", what)
	}
	secretID, err := publicid.Decode(publicid.KindSecret, passwordSecretID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%s password_secret_id must be a secret ID", what)
	}
	return secretID, nil
}

func ValidPort(port string) bool {
	number, err := strconv.ParseUint(port, 10, 16)
	return err == nil && number > 0
}

func PublicProxyHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return true
	}
	addr = addr.Unmap()
	return !addr.IsPrivate() && !addr.IsLoopback() && !addr.IsLinkLocalUnicast() && !addr.IsUnspecified()
}
