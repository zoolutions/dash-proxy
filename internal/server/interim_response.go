package server

import "net/http"

// isInformational reports whether a status is an interim response (RFC 9110
// section 15.2): one that goes out ahead of the response rather than being it.
// Every writer between ReverseProxy and the client passes these straight on and
// keeps its own state for the final status that follows.
//
// 101 is excluded: it ends the HTTP exchange, so net/http treats it as final.
func isInformational(statusCode int) bool {
	return statusCode >= 100 && statusCode <= 199 && statusCode != http.StatusSwitchingProtocols
}
