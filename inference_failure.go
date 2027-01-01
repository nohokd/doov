package main

// Only these codes may cross the private runner socket. Check text always
// comes from the local table, never from a worker or provider message.
type inferenceFailure string

const (
	providerAuth      inferenceFailure = "provider_auth"
	providerForbidden inferenceFailure = "provider_forbidden"
	providerModel     inferenceFailure = "provider_model"
	providerRejected  inferenceFailure = "provider_rejected"
	providerRateLimit inferenceFailure = "provider_rate_limit"
	providerService   inferenceFailure = "provider_service"
	providerTimeout   inferenceFailure = "provider_timeout"
	workerLaunch      inferenceFailure = "worker_launch"
	workerOutput      inferenceFailure = "worker_output"
)

var inferenceMessages = map[inferenceFailure]string{
	providerAuth:      "Provider authentication failed (401)",
	providerForbidden: "Provider access forbidden (403); check entitlement",
	providerModel:     "Provider model unavailable (404)",
	providerRejected:  "Provider rejected the request (400)",
	providerRateLimit: "Provider rate limit reached (429)",
	providerService:   "Provider service error",
	providerTimeout:   "Provider timeout",
	workerLaunch:      "Inference worker launch or execution failed",
	workerOutput:      "Invalid or unsafe inference worker output",
}

func (f inferenceFailure) Error() string {
	if msg := inferenceMessages[f]; msg != "" {
		return msg
	}
	return "Inference unavailable"
}

func inferenceMessage(err error) string {
	f, _ := err.(inferenceFailure)
	return f.Error()
}
