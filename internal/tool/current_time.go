package tool

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const maxTimezoneRunes = 100

// currentTimeArguments 用指针区分字段缺失与显式空字符串。
type currentTimeArguments struct {
	Timezone *string `json:"timezone"`
}

type currentTimeOutput struct {
	Timezone    string `json:"timezone"`
	CurrentTime string `json:"current_time"`
}

// getCurrentTime 返回指定时区的当前时间；时区缺省为 UTC，显式空字符串视为非法。
func (e *Executor) getCurrentTime(raw json.RawMessage) (any, error) {
	var args currentTimeArguments
	if err := decodeArguments(raw, &args); err != nil {
		return nil, err
	}
	zone := "UTC"
	if args.Timezone != nil {
		trimmed := strings.TrimSpace(*args.Timezone)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: timezone must not be empty when provided", ErrInvalidArguments)
		}
		if len([]rune(trimmed)) > maxTimezoneRunes {
			return nil, fmt.Errorf("%w: timezone exceeds %d characters", ErrInvalidArguments, maxTimezoneRunes)
		}
		// Local 取决于宿主机配置，不是明确的 IANA 时区，必须拒绝。
		if strings.EqualFold(trimmed, "Local") {
			return nil, fmt.Errorf("%w: %q is not an IANA timezone", ErrInvalidArguments, trimmed)
		}
		zone = trimmed
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("%w: unknown IANA timezone %q", ErrInvalidArguments, truncateField(zone))
	}
	return currentTimeOutput{
		Timezone:    location.String(),
		CurrentTime: e.now().In(location).Format(time.RFC3339),
	}, nil
}
