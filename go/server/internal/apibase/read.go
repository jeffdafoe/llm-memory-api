package apibase

import (
	"fmt"
	"io"
)

// ReadAnswer reads an outside service's answer, up to max bytes. A longer one
// is an error, not a cut-off text.
func ReadAnswer(body io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("the answer is larger than %d bytes", max)
	}
	return data, nil
}
