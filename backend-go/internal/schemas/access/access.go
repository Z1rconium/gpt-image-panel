package access

import "github.com/Z1rconium/gpt-image-panel/backend-go/internal/schemas/validate"

// AccessRequest mirrors backend/app/schemas/access.py:AccessRequest.
type AccessRequest struct {
	AccessKey      string `json:"access_key"`
	TurnstileToken string `json:"turnstile_token"`
}

// AccessStatusResponse mirrors backend/app/schemas/access.py:AccessStatusResponse.
type AccessStatusResponse struct {
	Authenticated    bool    `json:"authenticated"`
	ExpiresAt        *string `json:"expires_at"`
	TurnstileEnabled bool    `json:"turnstile_enabled"`
	TurnstileSiteKey *string `json:"turnstile_site_key"`
}

var accessAllowedFields = map[string]struct{}{
	"access_key":      {},
	"turnstile_token": {},
}

// DecodeAccessRequest strictly validates an AccessRequest JSON payload.
func DecodeAccessRequest(raw []byte) (AccessRequest, *validate.ValidationErrors) {
	errs := validate.NewJSONErrors(raw)
	obj, err := validate.DecodeJSONObject(raw)
	if err != nil {
		errs.Add("Input should be a valid dictionary or object to extract fields from")
		return AccessRequest{}, errs
	}

	var req AccessRequest
	if v, ok := obj["access_key"]; !ok {
		errs.Add("Field required", "access_key")
	} else if s, ok := validate.AsString(v, []string{"access_key"}, errs); ok {
		if validate.CheckStringBounds(s, 1, 4096, nil, []string{"access_key"}, errs) {
			req.AccessKey = s
		}
	}

	if v, ok := obj["turnstile_token"]; ok && v != nil {
		if s, ok := validate.AsString(v, []string{"turnstile_token"}, errs); ok {
			if validate.CheckStringBounds(s, 0, 4096, nil, []string{"turnstile_token"}, errs) {
				req.TurnstileToken = s
			}
		}
	}

	validate.CheckAllowedFields(obj, accessAllowedFields, nil, errs)
	if errs.HasErrors() {
		return AccessRequest{}, errs
	}
	return req, nil
}
