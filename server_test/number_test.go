package server

import (
	"math/big"

	"github.com/jackc/pgx/v5/pgtype"
)

type pgNumeric = pgtype.Numeric

func sameNumber(a, b string) bool {
	x, ok := new(big.Rat).SetString(a)
	y, ok2 := new(big.Rat).SetString(b)
	return ok && ok2 && x.Cmp(y) == 0
}
