package httpapi

import "net/http"

func returnPhotoRouteAllowed(r *http.Request) bool {
	switch r.Pattern {
	case "POST /priv/assets/upload-sessions", "POST /priv/assets/{assetID}/complete", "POST /priv/assets/{assetID}/grants", "DELETE /priv/assets/{assetID}":
		return true
	case "GET /priv/assets/{assetID}":
		return r.Method == http.MethodGet
	case "GET /priv/assets/{assetID}/{action}":
		return r.Method == http.MethodGet && r.PathValue("action") == "download"
	default:
		return false
	}
}
