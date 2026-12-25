package render

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	photosstep "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/photos/step"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
)

func photosStepCommandName(step photosstep.PhotosStepName) string {
	return strings.ToLower(strings.TrimPrefix(step.String(), "PHOTOS_STEP_NAME_"))
}

func PhotosRunNeedsStep() CommandFailure { return commandIsWrong("Name one Photos step.") }
func PhotosStepNameIsUnknown(name string) CommandFailure {
	return commandIsWrong(quotedForSentence(name) + " is not a Photos step.")
}
func PhotosRunLimitMustBePositive() CommandFailure {
	return commandIsWrong("--limit must be at least 1.")
}
func PhotosRecardNeedsCardStep() CommandFailure {
	return commandIsWrong("--recard applies only to write_photo_card.")
}
func PhotosCardRunNeedsSelection() CommandFailure {
	return commandIsWrong("Card runs need --photo or --limit.")
}
func ApplePhotosDoesNotAllowPictureFetching() CommandFailure {
	return archiveOrOperationFailed("Apple Photos does not give OpenTrawl full access, so pictures cannot be fetched.")
}
func PhotosPictureMirrorFolderIsMissing(pictureMirrorFolderPath string) CommandFailure {
	return archiveOrOperationFailed("The picture mirror folder " + pictureMirrorFolderPath + " is not there.")
}
func writePhotosStepRunResponse(writer io.Writer, response *photosstep.PhotosStepRunResponse) error {
	if path := response.GetExactInputAndOutputFilePath(); path != "" {
		return writeLine(writer, "The exact input and output is too large to print. It is in "+path+".")
	}
	for _, item := range response.GetStepItems() {
		var input, output proto.Message
		switch typedInput := item.GetStepInput().(type) {
		case *photosstep.PhotosStepRunItem_ReadAppleLibraryRequest:
			input = typedInput.ReadAppleLibraryRequest
		case *photosstep.PhotosStepRunItem_FetchPictureRequest:
			input = typedInput.FetchPictureRequest
		case *photosstep.PhotosStepRunItem_LookUpPlacesNearSpotRequest:
			input = typedInput.LookUpPlacesNearSpotRequest
		case *photosstep.PhotosStepRunItem_WritePhotoCardRequest:
			input = typedInput.WritePhotoCardRequest
		}
		switch typedOutput := item.GetStepOutput().(type) {
		case *photosstep.PhotosStepRunItem_AppleLibrarySnapshot:
			output = typedOutput.AppleLibrarySnapshot
		case *photosstep.PhotosStepRunItem_PictureFetchResult:
			output = typedOutput.PictureFetchResult
		case *photosstep.PhotosStepRunItem_NearbyPlacesLookupResult:
			output = typedOutput.NearbyPlacesLookupResult
		case *photosstep.PhotosStepRunItem_PhotoCard:
			output = typedOutput.PhotoCard
		}
		if err := writeExactPhotosStepMessage(writer, "input", input); err != nil {
			return err
		}
		if err := writeExactPhotosStepMessage(writer, "output", output); err != nil {
			return err
		}
	}
	if response.GetCompletedItemCount() == 0 {
		return writeLine(writer, "Nothing is waiting for "+photosStepCommandName(response.GetPhotosStepName())+".")
	}
	return nil
}

func writeExactPhotosStepMessage(writer io.Writer, role string, message proto.Message) error {
	if message == nil {
		return nil
	}
	serialized, err := (prototext.MarshalOptions{Multiline: true, Indent: "  "}).Marshal(message)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(writer, "%s %s {\n", role, message.ProtoReflect().Descriptor().Name()); err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(serialized), "\n"), "\n") {
		if _, err := fmt.Fprintln(writer, "  "+line); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintln(writer, "}")
	return err
}

// PreparePhotosStepRunResponseForTransport retains large exact output in the
// same library that renders it. Read-only runs bypass the subprocess transport.
func PreparePhotosStepRunResponseForTransport(response *photosstep.PhotosStepRunResponse, archivePath string) (*photosstep.PhotosStepRunResponse, error) {
	if proto.Size(response) <= 8<<20 {
		return response, nil
	}
	directory := filepath.Join(filepath.Dir(archivePath), "step-runs")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(directory, photosStepCommandName(response.GetPhotosStepName())+".txtpb")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := writePhotosStepRunResponse(file, response); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return &photosstep.PhotosStepRunResponse{
		PhotosStepName: response.GetPhotosStepName(), CompletedItemCount: response.GetCompletedItemCount(),
		ExactInputAndOutputFilePath: path,
	}, nil
}
