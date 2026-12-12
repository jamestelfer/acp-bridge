//go:build !linux && !darwin && !windows

package crushserver

import (
	"context"
	"errors"
)

func parentPIDs() (map[int]int, error) { return nil, errors.ErrUnsupported }

func anyListening(context.Context, []int, int) (bool, error) { return false, errors.ErrUnsupported }
