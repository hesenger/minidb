package main

import (
	"fmt"
	"strings"
	"time"
)

// tables measures the batch with which a program makes its tables and then adds their columns one by one, as the
// ones that keep a copy of each row that changes, and the same batch when there is nothing to do.
func tables(program string) {
	for _, size := range [][3]int{{30, 13, 0}, {120, 13, 0}, {30, 52, 0}, {30, 13, 600}} {
		s := startWith(program, "", "--tds", "0")
		db := s.createTDS("x")
		var others strings.Builder
		for t := range size[2] {
			fmt.Fprintf(&others, "CREATE TABLE old%d (id INT PRIMARY KEY", t)
			for c := range 30 {
				fmt.Fprintf(&others, ", c%d NVARCHAR(50) NULL", c)
			}
			others.WriteString(");\n")
		}
		began := time.Now()
		_, err := db.ExecContext(ctx, "PRINT 1;\n"+others.String())
		check(err)
		if size[2] > 0 {
			fmt.Printf("%4d CREATE TABLE of 31 columns: %6.2f s\n", size[2], time.Since(began).Seconds())
		}
		var b strings.Builder
		b.WriteString("IF SCHEMA_ID('log.a') IS NULL EXEC('CREATE SCHEMA [log.a]');\n")
		for t := range size[0] {
			fmt.Fprintf(&b, "IF OBJECT_ID(N'[log.a].[t%d]', N'U') IS NULL BEGIN CREATE TABLE [log.a].[t%[1]d] ([r] BIGINT NOT NULL, [id] BIGINT NOT NULL, PRIMARY KEY ([r], [id])); CREATE INDEX [ix] ON [log.a].[t%[1]d] ([id]); END\n", t)
			for c := range size[1] {
				fmt.Fprintf(&b, "IF COL_LENGTH(N'[log.a].[t%d]', N'c%d') IS NULL ALTER TABLE [log.a].[t%[1]d] ADD [c%[2]d] NVARCHAR(50) NULL;\n", t, c)
			}
		}
		var took [2]time.Duration
		for i := range took {
			began := time.Now()
			_, err := db.ExecContext(ctx, b.String())
			check(err)
			took[i] = time.Since(began)
		}
		fmt.Printf("%4d tables of %2d columns: %6.2f s, and %5.3f s when they are there, in a database with %d\n", size[0], size[1], took[0].Seconds(), took[1].Seconds(), size[2])
		db.Close()
		s.stop()
	}
}
