package plugin

import "errors"

// ErrEstimateUnavailable reports that a cost plugin cannot price a proposal from
// the facts it has. It means the financial impact is unknown, not zero.
var ErrEstimateUnavailable = errors.New("cost estimate unavailable")
