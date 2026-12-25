package picturefetch

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	photo "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/photo"
	"github.com/opentrawl/opentrawl/trawlkit/prototransport"
)

const (
	// LocalOpenTrawlAppPhotoFetchSocketFileName is the user-private Unix domain
	// socket served by OpenTrawl.app while it is running in local archive mode.
	LocalOpenTrawlAppPhotoFetchSocketFileName = "photo-fetch.sock"

	localOpenTrawlAppPhotoFetchDialTimeout    = 2 * time.Second
	localOpenTrawlAppPhotoFetchRequestTimeout = 95 * time.Second
)

// ErrLocalOpenTrawlAppPhotoFetchUnavailable reports that OpenTrawl.app is not
// listening on its local photo-fetch socket for this archive state root.
var ErrLocalOpenTrawlAppPhotoFetchUnavailable = errors.New("running OpenTrawl.app is not listening for local photo fetches")

// LocalOpenTrawlAppPhotoFetchSocketPath returns the Unix socket path where the
// running OpenTrawl.app accepts local Apple Photos fetch requests.
func LocalOpenTrawlAppPhotoFetchSocketPath(stateRoot string) string {
	return filepath.Join(strings.TrimSpace(stateRoot), LocalOpenTrawlAppPhotoFetchSocketFileName)
}

// FetchPictureViaLocalOpenTrawlAppSocket asks the running OpenTrawl.app (which
// holds macOS Apple Photos Full Access) to fetch and cache one photo on behalf
// of a CLI, SSH, or stdio MCP process whose parent app lacks Photos permission.
func FetchPictureViaLocalOpenTrawlAppSocket(
	ctx context.Context,
	stateRoot string,
	applePhotoUUID string,
) (*photo.PictureFetchResult, error) {
	trimmedStateRoot := strings.TrimSpace(stateRoot)
	trimmedPhotoUUID := strings.ToUpper(strings.TrimSpace(applePhotoUUID))
	if trimmedStateRoot == "" || trimmedPhotoUUID == "" {
		return nil, ErrLocalOpenTrawlAppPhotoFetchUnavailable
	}
	socketPath := LocalOpenTrawlAppPhotoFetchSocketPath(trimmedStateRoot)
	dialer := &net.Dialer{Timeout: localOpenTrawlAppPhotoFetchDialTimeout}
	connection, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		if isLocalAppPhotoFetchSocketUnavailableError(err) {
			return nil, ErrLocalOpenTrawlAppPhotoFetchUnavailable
		}
		return nil, fmt.Errorf("connect to OpenTrawl.app photo socket: %w", err)
	}
	defer func() { _ = connection.Close() }()

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(localOpenTrawlAppPhotoFetchRequestTimeout)
	}
	_ = connection.SetDeadline(deadline)

	stopWatchingContext := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stopWatchingContext()

	request := &photo.LocalOpenTrawlAppPhotoFetchRequest{
		ApplePhotoUuid: trimmedPhotoUUID,
	}
	if err := prototransport.WriteDelimited(connection, request); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("send photo fetch request to OpenTrawl.app: %w", err)
	}

	var response photo.LocalOpenTrawlAppPhotoFetchResponse
	if err := prototransport.ReadDelimited(bufio.NewReader(connection), &response); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("read photo fetch response from OpenTrawl.app: %w", err)
	}
	if result := response.GetPictureFetchResult(); result != nil {
		return result, nil
	}
	if failureMessage := strings.TrimSpace(response.GetFetchFailureMessage()); failureMessage != "" {
		return nil, errors.New(failureMessage)
	}
	return nil, errors.New("OpenTrawl.app returned an empty photo fetch response")
}

func isLocalAppPhotoFetchSocketUnavailableError(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED)
}
