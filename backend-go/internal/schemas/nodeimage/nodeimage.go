package nodeimage

// NodeImageUploadResponse mirrors backend/app/schemas/nodeimage.py:NodeImageUploadResponse.
type NodeImageUploadResponse struct {
	URL      string `json:"url"`
	Markdown string `json:"markdown"`
}

// NodeImageBatchUploadItem mirrors backend/app/schemas/nodeimage.py:NodeImageBatchUploadItem.
type NodeImageBatchUploadItem struct {
	ImageID  string  `json:"image_id"`
	Filename *string `json:"filename"`
	Status   string  `json:"status"`
	URL      *string `json:"url"`
	Markdown *string `json:"markdown"`
	Error    *string `json:"error"`
}

// NodeImageUploadJobStatus mirrors backend/app/schemas/nodeimage.py:NodeImageUploadJobStatus.
type NodeImageUploadJobStatus struct {
	JobID          string                     `json:"job_id"`
	Status         string                     `json:"status"`
	Stage          *string                    `json:"stage"`
	Message        *string                    `json:"message"`
	Progress       int                        `json:"progress"`
	RequestedCount int                        `json:"requested_count"`
	ProcessedCount int                        `json:"processed_count"`
	UploadedCount  int                        `json:"uploaded_count"`
	FailedCount    int                        `json:"failed_count"`
	CancelledCount int                        `json:"cancelled_count"`
	Results        []NodeImageBatchUploadItem `json:"results"`
	CreatedAt      *string                    `json:"created_at"`
	StartedAt      *string                    `json:"started_at"`
	CompletedAt    *string                    `json:"completed_at"`
	UpdatedAt      *string                    `json:"updated_at"`
	Error          *string                    `json:"error"`
	StatusURL      *string                    `json:"status_url"`
	EventsURL      *string                    `json:"events_url"`
	CancelURL      *string                    `json:"cancel_url"`
}
