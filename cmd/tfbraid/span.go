package main

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const day = 24 * time.Hour

// errSpan is what a text that is no time is refused with.
var errSpan = errors.New("want a duration such as 28d or 72h")

// parseSpan reads a duration that can also be given in days, as in 28d or
// 1d12h: Go has no unit above the hour. It is the one parser of every option
// that takes a time: -since, -wait, and -lease. The parts are written one
// after the other, with no sign between them. Nothing below zero is one,
// and nothing that is more than a duration can hold, about 292 years: the
// sum of the days and the rest would wrap around to a time below zero.
func parseSpan(text string) (time.Duration, error) {
	rest, total := text, time.Duration(0)
	if days, after, ok := strings.Cut(text, "d"); ok {
		n, err := strconv.ParseUint(days, 10, 16) // up to 179 years, which a duration holds
		if err != nil {
			return 0, errSpan
		}
		// A sign after the days is none of a time: 1d+1h is not 25h.
		if strings.HasPrefix(after, "+") || strings.HasPrefix(after, "-") {
			return 0, errSpan
		}
		rest, total = after, time.Duration(n)*day
	}
	if rest != "" {
		d, err := time.ParseDuration(rest)
		if err != nil || d < 0 || d > math.MaxInt64-total {
			return 0, errSpan
		}
		total += d
	}
	if text == "" || total < 0 {
		return 0, errSpan
	}
	return total, nil
}

func spanText(d time.Duration) string {
	if d%day == 0 {
		return fmt.Sprintf("%dd", d/day)
	}
	return d.String()
}

// span is the value of an option that takes a time which is more than
// nothing, such as the window of -since.
type span time.Duration

func (s *span) String() string { return spanText(time.Duration(*s)) }

func (s *span) Set(text string) error {
	total, err := parseSpan(text)
	if err != nil {
		return err
	}
	if total <= 0 {
		return errors.New("must be more than nothing")
	}
	*s = span(total)
	return nil
}

// spanOf is the value of an option that sets a duration of the options of a
// command, read like every other time (parseSpan). orNone takes 0 as well,
// which for -wait is not to queue.
type spanOf struct {
	to     *time.Duration
	orNone bool
}

// spanVar defines an option that takes a time, in days too; what to has is
// the default.
func spanVar(flags *flag.FlagSet, to *time.Duration, name string, orNone bool, usage string) {
	flags.Var(spanOf{to, orNone}, name, usage)
}

// String is the default in the help of a command. The flag package also asks
// a value that it made itself, which points nowhere.
func (s spanOf) String() string {
	if s.to == nil {
		return spanText(0)
	}
	return spanText(*s.to)
}

func (s spanOf) Set(text string) error {
	total, err := parseSpan(text)
	if err != nil {
		return err
	}
	if total == 0 && !s.orNone {
		return errors.New("must be more than nothing")
	}
	*s.to = total
	return nil
}
