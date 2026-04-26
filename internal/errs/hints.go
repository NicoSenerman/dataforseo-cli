package errs

// hints is the curated recovery-hint registry keyed by DataForSEO status_code (FR-046).
// Exact matches take precedence; family fallbacks cover unseen codes in the same class.
var hints = map[int]string{
	40000: "Bad request. Check required flags and the endpoint schema in --help.",
	40101: "Run 'dfseo auth' to re-enter credentials, or verify the API password in the DataForSEO dashboard.",
	40102: "Authentication is required — run 'dfseo auth' or set DFSEO_LOGIN / DFSEO_PASSWORD.",
	40202: "Daily limit reached. Wait until 00:00 UTC or raise the plan limit in the DataForSEO dashboard.",
	40203: "Insufficient account balance. Top up in the DataForSEO dashboard.",
	40401: "Task or resource not found. Verify the id/path and that the task has not expired.",
	42900: "Rate limit exceeded. The CLI retries 5xx but not 4xx — back off and try again.",
	50000: "DataForSEO returned a server error. The request was retried automatically — if you still see this, the service may be having an incident.",
}

// familyRepresentatives picks a canonical hint for each 3-digit family (401, 402, 404, 429, 5xx).
// Any code whose first 3 digits match delegates to this entry when no exact hint exists.
var familyRepresentatives = map[int]int{
	400: 40000,
	401: 40101,
	402: 40202,
	404: 40401,
	429: 42900,
}

// HintFor returns a recovery hint for status. Precedence: exact code → 3-digit family → 5xx bucket → "".
func HintFor(status int) string {
	if status <= 0 {
		return ""
	}
	if h, ok := hints[status]; ok {
		return h
	}
	// 3-digit family (e.g. 40199 → 401 → 40101).
	if rep, ok := familyRepresentatives[status/100]; ok {
		if h, ok := hints[rep]; ok {
			return h
		}
	}
	// 5xx bucket: any code starting with 5 falls back to the generic server-error hint.
	if status/10000 == 5 {
		if h, ok := hints[50000]; ok {
			return h
		}
	}
	return ""
}
