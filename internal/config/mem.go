package config

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Mem is an amount of memory in MB, written "256G" in the config; -1 means
// no limit.
type Mem int

var memForm = regexp.MustCompile(`^(\d+)([KMGT]?)B?$`)

// ParseMem reads a Slurm memory size; a number without a unit is in MB.
func ParseMem(s string) (mb int, ok bool) {
	m := memForm.FindStringSubmatch(strings.ToUpper(strings.TrimSpace(s)))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n > 1<<40 {
		return 0, false
	}
	switch m[2] {
	case "K":
		return (n + 1023) / 1024, true
	case "G":
		return n << 10, true
	case "T":
		return n << 20, true
	}
	return n, true
}

// UnmarshalText insists on a unit: a bare 256 would be 256 MB to Slurm.
func (m *Mem) UnmarshalText(text []byte) error {
	s := strings.TrimSpace(string(text))
	if s == "-1" {
		*m = -1
		return nil
	}
	mb, ok := ParseMem(s)
	if !ok || mb == 0 || strings.Trim(s, "0123456789") == "" {
		return fmt.Errorf("memory %q: write an amount with its unit, such as \"256G\", or -1 for no limit", s)
	}
	*m = Mem(mb)
	return nil
}

func (m Mem) MarshalText() ([]byte, error) { return []byte(m.String()), nil }

func (m Mem) String() string {
	switch {
	case m < 0:
		return "-1"
	case m%1024 == 0:
		return strconv.Itoa(int(m)/1024) + "G"
	}
	return strconv.Itoa(int(m)) + "M"
}
