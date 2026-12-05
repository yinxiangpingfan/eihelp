package api

import "io"

func ioUnexpectedEOF() error { return io.ErrUnexpectedEOF }
