package telemetry

import "database/sql/driver"

// rowsWrappers[mask] は、mask のビットが立っている拡張のインターフェースだけを持つ型で dbRows を包む。
// ビットは rowsExtMask の順（1 RowsNextResultSet、2 DatabaseTypeName、4 Length、8 Nullable、16 PrecisionScale、32 ScanType）。
// 元の Rows が持たないインターフェースを持つように見せないため、組み合わせごとに型を分ける（64 通り）。
// 型は機械的に並べたもの。組み合わせが正しいことは db_test.go の TestRowsWrappersExposeOnlyWhatTheDriverHas が確かめる。
var rowsWrappers = [64]func(r *dbRows) driver.Rows{
	func(r *dbRows) driver.Rows { return r },
	func(r *dbRows) driver.Rows { return &dbRows01{r, r.next.(rowsNextResultSet)} },
	func(r *dbRows) driver.Rows { return &dbRows02{r, r.next.(rowsDatabaseTypeName)} },
	func(r *dbRows) driver.Rows {
		return &dbRows03{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName)}
	},
	func(r *dbRows) driver.Rows { return &dbRows04{r, r.next.(rowsLength)} },
	func(r *dbRows) driver.Rows { return &dbRows05{r, r.next.(rowsNextResultSet), r.next.(rowsLength)} },
	func(r *dbRows) driver.Rows { return &dbRows06{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength)} },
	func(r *dbRows) driver.Rows {
		return &dbRows07{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength)}
	},
	func(r *dbRows) driver.Rows { return &dbRows08{r, r.next.(rowsNullable)} },
	func(r *dbRows) driver.Rows { return &dbRows09{r, r.next.(rowsNextResultSet), r.next.(rowsNullable)} },
	func(r *dbRows) driver.Rows { return &dbRows10{r, r.next.(rowsDatabaseTypeName), r.next.(rowsNullable)} },
	func(r *dbRows) driver.Rows {
		return &dbRows11{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsNullable)}
	},
	func(r *dbRows) driver.Rows { return &dbRows12{r, r.next.(rowsLength), r.next.(rowsNullable)} },
	func(r *dbRows) driver.Rows {
		return &dbRows13{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsNullable)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows14{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows15{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable)}
	},
	func(r *dbRows) driver.Rows { return &dbRows16{r, r.next.(rowsPrecisionScale)} },
	func(r *dbRows) driver.Rows {
		return &dbRows17{r, r.next.(rowsNextResultSet), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows18{r, r.next.(rowsDatabaseTypeName), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows19{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows { return &dbRows20{r, r.next.(rowsLength), r.next.(rowsPrecisionScale)} },
	func(r *dbRows) driver.Rows {
		return &dbRows21{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows22{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows23{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows { return &dbRows24{r, r.next.(rowsNullable), r.next.(rowsPrecisionScale)} },
	func(r *dbRows) driver.Rows {
		return &dbRows25{r, r.next.(rowsNextResultSet), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows26{r, r.next.(rowsDatabaseTypeName), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows27{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows28{r, r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows29{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows30{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows31{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale)}
	},
	func(r *dbRows) driver.Rows { return &dbRows32{r, r.next.(rowsScanType)} },
	func(r *dbRows) driver.Rows { return &dbRows33{r, r.next.(rowsNextResultSet), r.next.(rowsScanType)} },
	func(r *dbRows) driver.Rows { return &dbRows34{r, r.next.(rowsDatabaseTypeName), r.next.(rowsScanType)} },
	func(r *dbRows) driver.Rows {
		return &dbRows35{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows { return &dbRows36{r, r.next.(rowsLength), r.next.(rowsScanType)} },
	func(r *dbRows) driver.Rows {
		return &dbRows37{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows38{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows39{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows { return &dbRows40{r, r.next.(rowsNullable), r.next.(rowsScanType)} },
	func(r *dbRows) driver.Rows {
		return &dbRows41{r, r.next.(rowsNextResultSet), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows42{r, r.next.(rowsDatabaseTypeName), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows43{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows44{r, r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows45{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows46{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows47{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows { return &dbRows48{r, r.next.(rowsPrecisionScale), r.next.(rowsScanType)} },
	func(r *dbRows) driver.Rows {
		return &dbRows49{r, r.next.(rowsNextResultSet), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows50{r, r.next.(rowsDatabaseTypeName), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows51{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows52{r, r.next.(rowsLength), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows53{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows54{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows55{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows56{r, r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows57{r, r.next.(rowsNextResultSet), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows58{r, r.next.(rowsDatabaseTypeName), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows59{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows60{r, r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows61{r, r.next.(rowsNextResultSet), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows62{r, r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
	func(r *dbRows) driver.Rows {
		return &dbRows63{r, r.next.(rowsNextResultSet), r.next.(rowsDatabaseTypeName), r.next.(rowsLength), r.next.(rowsNullable), r.next.(rowsPrecisionScale), r.next.(rowsScanType)}
	},
}

type dbRows01 struct {
	*dbRows
	rowsNextResultSet
}

type dbRows02 struct {
	*dbRows
	rowsDatabaseTypeName
}

type dbRows03 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
}

type dbRows04 struct {
	*dbRows
	rowsLength
}

type dbRows05 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
}

type dbRows06 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
}

type dbRows07 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
}

type dbRows08 struct {
	*dbRows
	rowsNullable
}

type dbRows09 struct {
	*dbRows
	rowsNextResultSet
	rowsNullable
}

type dbRows10 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsNullable
}

type dbRows11 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsNullable
}

type dbRows12 struct {
	*dbRows
	rowsLength
	rowsNullable
}

type dbRows13 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsNullable
}

type dbRows14 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
}

type dbRows15 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
}

type dbRows16 struct {
	*dbRows
	rowsPrecisionScale
}

type dbRows17 struct {
	*dbRows
	rowsNextResultSet
	rowsPrecisionScale
}

type dbRows18 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsPrecisionScale
}

type dbRows19 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsPrecisionScale
}

type dbRows20 struct {
	*dbRows
	rowsLength
	rowsPrecisionScale
}

type dbRows21 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsPrecisionScale
}

type dbRows22 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsPrecisionScale
}

type dbRows23 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsPrecisionScale
}

type dbRows24 struct {
	*dbRows
	rowsNullable
	rowsPrecisionScale
}

type dbRows25 struct {
	*dbRows
	rowsNextResultSet
	rowsNullable
	rowsPrecisionScale
}

type dbRows26 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsNullable
	rowsPrecisionScale
}

type dbRows27 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsNullable
	rowsPrecisionScale
}

type dbRows28 struct {
	*dbRows
	rowsLength
	rowsNullable
	rowsPrecisionScale
}

type dbRows29 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsNullable
	rowsPrecisionScale
}

type dbRows30 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
	rowsPrecisionScale
}

type dbRows31 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
	rowsPrecisionScale
}

type dbRows32 struct {
	*dbRows
	rowsScanType
}

type dbRows33 struct {
	*dbRows
	rowsNextResultSet
	rowsScanType
}

type dbRows34 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsScanType
}

type dbRows35 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsScanType
}

type dbRows36 struct {
	*dbRows
	rowsLength
	rowsScanType
}

type dbRows37 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsScanType
}

type dbRows38 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsScanType
}

type dbRows39 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsScanType
}

type dbRows40 struct {
	*dbRows
	rowsNullable
	rowsScanType
}

type dbRows41 struct {
	*dbRows
	rowsNextResultSet
	rowsNullable
	rowsScanType
}

type dbRows42 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsNullable
	rowsScanType
}

type dbRows43 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsNullable
	rowsScanType
}

type dbRows44 struct {
	*dbRows
	rowsLength
	rowsNullable
	rowsScanType
}

type dbRows45 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsNullable
	rowsScanType
}

type dbRows46 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
	rowsScanType
}

type dbRows47 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
	rowsScanType
}

type dbRows48 struct {
	*dbRows
	rowsPrecisionScale
	rowsScanType
}

type dbRows49 struct {
	*dbRows
	rowsNextResultSet
	rowsPrecisionScale
	rowsScanType
}

type dbRows50 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsPrecisionScale
	rowsScanType
}

type dbRows51 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsPrecisionScale
	rowsScanType
}

type dbRows52 struct {
	*dbRows
	rowsLength
	rowsPrecisionScale
	rowsScanType
}

type dbRows53 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsPrecisionScale
	rowsScanType
}

type dbRows54 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsPrecisionScale
	rowsScanType
}

type dbRows55 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsPrecisionScale
	rowsScanType
}

type dbRows56 struct {
	*dbRows
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows57 struct {
	*dbRows
	rowsNextResultSet
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows58 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows59 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows60 struct {
	*dbRows
	rowsLength
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows61 struct {
	*dbRows
	rowsNextResultSet
	rowsLength
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows62 struct {
	*dbRows
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}

type dbRows63 struct {
	*dbRows
	rowsNextResultSet
	rowsDatabaseTypeName
	rowsLength
	rowsNullable
	rowsPrecisionScale
	rowsScanType
}
