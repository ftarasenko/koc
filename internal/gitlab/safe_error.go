package gitlab

type operationError struct {
	message string
	cause   error
}

func (e *operationError) Error() string { return e.message }
func (e *operationError) Unwrap() error { return e.cause }

// Transport and server errors can contain credentials and signed URLs.
func safeError(message string, cause error) error {
	return &operationError{message: message, cause: cause}
}
