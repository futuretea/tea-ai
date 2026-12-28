package sample

import "database/sql"

func bad() (*sql.DB, error) { return sql.Open("sqlite", "x.db") }
