//go:build !linux && !darwin

package worker

import "errors"

var errNoProcessTable = errors.New("this system has no process table Mesh can read")

func hostProcesses() ([]int, error) { return nil, errNoProcessTable }

func processArguments(int) ([]string, error) { return nil, errNoProcessTable }

func processParent(int) int { return 0 }

func processDefunct(int) bool { return false }
