package domain

// ErrPeriodNotRegistered: financial-close-svc has no fiscal period for the legal entity and date (it answers
// close_status UNREGISTERED). Nothing is posted into such a period (REF-05: no silent fallback to open). It is refused
// exactly as ErrPeriodLocked is (errors.Is matches it), with its own message.
var ErrPeriodNotRegistered error = periodNotRegistered{}

type periodNotRegistered struct{}

func (periodNotRegistered) Error() string {
	return "no fiscal period is registered with financial-close-svc for this legal entity and date; nothing is posted into it"
}

// Is makes ErrPeriodNotRegistered match ErrPeriodLocked, so every path that refuses a locked period refuses this.
func (periodNotRegistered) Is(target error) bool { return target == ErrPeriodLocked }
