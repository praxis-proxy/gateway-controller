package attach

import (
	"strings"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// what the api allows a condition message to hold
const maxMessageLen = 32768

// finding is why a condition does not hold.
type finding[Reason ~string] struct {
	reason  Reason
	message string
}

func newCondition[Kind, Reason ~string](
	kind Kind, holds bool, reason Reason, generation int64, message string,
) metav1.Condition {
	status := metav1.ConditionFalse
	if holds {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{
		Type:               string(kind),
		Status:             status,
		ObservedGeneration: generation,
		Reason:             string(reason),
		Message:            truncate(message),
	}
}

// truncate cuts on a rune boundary.
func truncate(message string) string {
	if len(message) <= maxMessageLen {
		return message
	}
	end := maxMessageLen
	for end > 0 && !utf8.RuneStart(message[end]) {
		end--
	}
	return message[:end]
}

// deref reads an optional field whose empty value means something.
func deref[T any](field *T, fallback T) T {
	if field == nil {
		return fallback
	}
	return *field
}

// orDefault reads an optional field whose empty value means unset.
func orDefault[T comparable](field *T, fallback T) T {
	var zero T
	if field == nil || *field == zero {
		return fallback
	}
	return *field
}

// listed names listeners in a message.
func listed(names []string) string {
	if len(names) == 1 {
		return "listener " + names[0]
	}
	return "listeners " + strings.Join(names, ", ")
}
