package common

// MessageResponse mirrors backend/app/schemas/common.py:MessageResponse.
type MessageResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
}
