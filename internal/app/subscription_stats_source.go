package app

import (
	"light-media/internal/subscriptionstats"
)

// This is the current actual Lark→TMDB add call, not an arbitrary catalog DTO.
// Its Meta is the sealed add() parser state, and MediaInfo is the fresh source
// projection carried by the authenticated preceding notice.post statement.
func sourceLarkRegistration(payload sourceBusinessNotice) ([]byte, error) {
	if len(payload.Registration) == 0 {
		return nil, subscriptionstats.ErrDependency
	}
	return subscriptionstats.BuildRegistration(payload.Registration)
}
