package output

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	photosstep "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/photos/step"
)

// ProcessOutputStreams connects the renderer or the wire protocol to stdout and stderr.
func ProcessOutputStreams() (stdout io.Writer, stderr io.Writer) {
	return os.Stdout, os.Stderr
}

type UsageError struct {
	Err error
}

type HumanFacingErrorMessage string

func (message HumanFacingErrorMessage) Error() string {
	return string(message)
}

func (e UsageError) Error() string {
	if e.Err == nil {
		return "usage error"
	}
	return e.Err.Error()
}

func (e UsageError) Unwrap() error {
	return e.Err
}

type ErrorDescription struct {
	Code                string
	Message             string
	LockPath            string
	PhotosStepsNotBuilt []photosstep.PhotosStepName
}

type ErrorDescriptionProvider interface {
	ErrorDescription() ErrorDescription
}

func ErrorDescriptionFor(err error) ErrorDescription {
	description := ErrorDescription{
		Code:    "command_failed",
		Message: "command failed",
	}
	if err == nil {
		return description
	}
	var descriptionProvider ErrorDescriptionProvider
	if errors.As(err, &descriptionProvider) {
		description = descriptionProvider.ErrorDescription()
		// A trawler's own code, such as "source_store", names the step that
		// failed. That macOS refused access is what the reader must know.
		if errors.Is(err, os.ErrPermission) {
			description.Code = "permission"
		}
	} else {
		description.Message = err.Error()
		switch {
		case errors.Is(err, context.Canceled):
			description.Code = "cancelled"
			description.Message = "command cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			description.Code = "deadline_exceeded"
			description.Message = "command timed out"
		case errors.Is(err, os.ErrPermission):
			description.Code = "permission"
		case errors.Is(err, os.ErrNotExist):
			description.Code = "unavailable"
		case IsUsage(err):
			description.Code = "usage"
		}
	}
	description.Code = firstNonEmpty(description.Code, "command_failed")
	description.Message = firstNonEmpty(description.Message, err.Error(), "command failed")
	return description
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func IsUsage(err error) bool {
	var usage UsageError
	return errors.As(err, &usage)
}
