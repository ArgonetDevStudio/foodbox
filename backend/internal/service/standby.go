package service

// ErrReadOnlyStandby rejects work that would crawl, call OCR, write the
// database, or send Slack messages from an instance that does not hold the
// database writer lock.
var ErrReadOnlyStandby error = readOnlyStandbyError{}

type readOnlyStandbyError struct{}

func (readOnlyStandbyError) Error() string     { return "this instance is a read-only standby" }
func (readOnlyStandbyError) HTTPStatus() int   { return 503 }
func (readOnlyStandbyError) ErrorCode() string { return "WRITER_STANDBY" }

func alwaysWriter() bool { return true }
