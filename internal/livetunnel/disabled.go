//go:build !live

package livetunnel

import "net/http"

func Secrets(string) []Secret { return nil }
func Bootstrap() string       { return "" }

type Placeholders struct{}

func GuestHeaders() Placeholders                                                  { return Placeholders{} }
func (Placeholders) Transport(_ string, next http.RoundTripper) http.RoundTripper { return next }
