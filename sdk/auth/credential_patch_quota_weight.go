package auth

import (
	"fmt"

	"github.com/MoeForge/moego/json"
)

// parseQuotaWeightPatchValue validates a quota_weight patch value; nil removes the field
func parseQuotaWeightPatchValue(value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	number, okNumber := value.(json.Number)
	quotaWeight, errQuotaWeight := number.Float64()
	if !okNumber || errQuotaWeight != nil || quotaWeight <= 0 || quotaWeight > 1000 {
		return nil, fmt.Errorf("quota_weight must be a number above 0 and at most 1000")
	}
	return quotaWeight, nil
}
