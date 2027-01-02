package server

import (
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Pieces that the readers of the server look for, and characters of one to four bytes, accents that come after
// their letter, and spaces that do not show.
var pieces = strings.Split(`'|"|[|]|(|)|{|}|<|>|</|/>|<!--|-->|<![CDATA[|]]>|<?|&|&#x|&#|;|%|_|^|-|--|/*|*/|\|\u|\u00|\uD83D|\n|@|$|$.|$.a|#|##|.|,|:|=|0x|N'|0|1|7|12|99|2026-01-31|01/02/2026|00:00:00|00:00:00.1|T|Z|+00:00|%s|%d|%5s|[1]|[^|[a-|tru|fals|nul|e|E5|?|$1|$99|@p1|@P0|#a|a|b|item|dbo.|sys.|text()|@v|action|create|-1|9223372036854775807|-9223372036854775808| |  `, "|")
var letters = []string{"é", "ã", "Ç", "ß", "e\u0301", "\u0301", "漢", "ｱ", "😀", "\u200b", "\ufeff", "\u00a0", "\u007f", "\u0080", "\u07ff", "\uffff", "\U0010ffff", "\u212a", "İ"}
var broken = []string{"\xff", "\xc3", "\xa9", "\xe6\xbc", "\xf0\x9f\x98", "\xed\xa0\x80", "\xc0\x80", "\xf4\x90\x80\x80", "\x00", "\x80"}

func someText(r *rand.Rand) string {
	var b strings.Builder
	for range r.IntN(7) {
		if r.IntN(2) == 0 {
			b.WriteString(pieces[r.IntN(len(pieces))])
		} else {
			b.WriteString(letters[r.IntN(len(letters))])
		}
	}
	return b.String()
}

// Functions and statements. The question marks are where texts go, and the # where numbers go.
var functions = []string{
	"LEFT(?, #)", "RIGHT(?, #)", "SUBSTRING(?, #, #)", "STUFF(?, #, #, ?)", "LEN(?)", "REVERSE(?)", "UPPER(?)", "LOWER(?)", "LTRIM(?)", "RTRIM(?)", "TRIM(?)",
	"QUOTENAME(?)", "QUOTENAME(?, ?)", "DATALENGTH(CAST(? AS NVARCHAR(50)))", "REPLACE(?, ?, ?)", "TRANSLATE(?, ?, ?)", "CHARINDEX(?, ?)", "CHARINDEX(?, ?, #)",
	"PATINDEX(?, ?)", "REPLICATE(?, #)", "CHAR(#)", "NCHAR(#)", "CONCAT(?, ?, #)", "CHECKSUM(?, ?)", "HASHBYTES(?, ?)", "HASHBYTES('MD5', ?)", "JSON_VALUE(?, ?)",
	"JSON_QUERY(?, ?)", "ISJSON(?)", "ISJSON('[?]')", "JSON_VALUE('{\"a\":?}', '$.a')", "CONVERT(DATETIME, ?)", "TRY_CONVERT(DATE, ?)", "CONVERT(DATETIME, ?, 103)",
	"TRY_CONVERT(DATETIME, ?, 103)", "TRY_CONVERT(DATETIME, '01/02/2026?', 103)", "CONVERT(NVARCHAR(#), ?)", "CAST(? AS VARCHAR(3))", "CAST(? AS NCHAR(4))",
	"TRY_CONVERT(INT, ?)", "TRY_CONVERT(DECIMAL(9,2), ?)", "TRY_CONVERT(UNIQUEIDENTIFIER, ?)", "ISNUMERIC(?)", "CONVERT(VARBINARY(9), ?, 1)", "CONVERT(VARBINARY(9), ?, 2)",
	"CONVERT(VARBINARY(9), ?)", "CAST(0x? AS NVARCHAR(9))", "FORMAT(GETDATE(), ?)", "FORMAT(12.5, ?)", "FORMAT(#, ?, ?)", "DATEADD(DAY, #, ?)", "DATEDIFF(DAY, ?, ?)",
	"DATENAME(MONTH, ?)", "DATEADD(YEAR, #, '2026-01-31')", "DATEFROMPARTS(#, #, #)", "ROUND(#, #)", "POWER(#, #)", "ABS(#)", "OBJECT_ID(?)", "OBJECT_ID(?, ?)",
	"COL_LENGTH(?, ?)", "SERVERPROPERTY(?)", "? AT TIME ZONE ?", "GETDATE() AT TIME ZONE ?",
}

// Some of the statements take it away.
const items = "CREATE TABLE item (id INT IDENTITY PRIMARY KEY, name NVARCHAR(200)); INSERT INTO item (name) VALUES ('ação'), ('a😀b'), ('e\u0301t')"

var statements = []string{
	items, "SELECT TOP (#) id, LAG(name, #, ?) OVER (ORDER BY name), LEAD(id, #) OVER (ORDER BY id), NTILE(#) OVER (ORDER BY id) FROM item ORDER BY id OFFSET # ROWS FETCH NEXT # ROWS ONLY",
	"SELECT SUM(id) OVER (ORDER BY id ROWS BETWEEN # PRECEDING AND CURRENT ROW), SUM(CAST(# AS BIGINT)) OVER (ORDER BY id) FROM item",
	"DECLARE @n BIGINT = #, @d DECIMAL(18,4) = #, @s NVARCHAR(4) = ?; SET @n += #; SET @d *= #; SELECT @n, @d, @n - @d, -@n, @s + ?, CAST(@d AS INT), CAST(@n AS DECIMAL(9,2)), CAST(@s AS INT)",
	"CREATE TABLE #n (id INT IDENTITY(#, #), a DECIMAL(9,2), b SMALLDATETIME); INSERT INTO #n (a) VALUES (#), (#); UPDATE #n SET a = a * #, b = ?; SELECT AVG(a), MAX(b), SUM(a) FROM #n; DROP TABLE #n", "SELECT 1 WHERE ? LIKE ?", "SELECT 1 WHERE ? LIKE ? ESCAPE ?", "SELECT 1 WHERE ? LIKE ? COLLATE Latin1_General_BIN2",
	"SELECT id FROM item WHERE name LIKE ? ORDER BY name", "SELECT * FROM OPENJSON(?)", "SELECT * FROM OPENJSON(?) WITH (a INT, b NVARCHAR(5) '$.?')",
	"SELECT ? AS a, name AS [?] FROM item FOR JSON PATH", "SELECT ? AS [@a], name AS b FROM item FOR XML PATH(?), ROOT(?)",
	"DECLARE @x XML = ?; SELECT t.c.value('@v', 'INT') FROM @x.nodes('/a/b') t(c)",
	"DECLARE @x XML = '<a v=\"?\">?</a>'; SELECT t.c.value('.', 'NVARCHAR(9)'), t.c.value('@v', 'NVARCHAR(9)') FROM @x.nodes('/a') t(c)",
	"DECLARE @x XML = '<a/>'; SELECT t.c.value('?', 'INT') FROM @x.nodes('?') t(c)",
	"SELECT ABS(#) + #, # * #, # / #, # % #, -(#), SUM(x) FROM (SELECT # AS x UNION ALL SELECT #) q", "RAISERROR(?, 16, 1, ?, #)", "RAISERROR('%?', 16, 1, ?)", "PRINT ?",
	"BEGIN TRY THROW 50001, ?, 1 END TRY BEGIN CATCH SELECT ERROR_MESSAGE() END CATCH", "WAITFOR DELAY ?", "WAITFOR DELAY '00:00:0?'", "WAITFOR DELAY '00:00:00.?'",
	"INSERT INTO item (name) VALUES (?)", "INSERT INTO item (name) SELECT ? UNION SELECT ?", "UPDATE item SET name = name + ? WHERE name = ? OR id = #",
	"DELETE FROM item WHERE name >= ? AND id > 50", "MERGE item AS t USING (SELECT ? AS name) AS s ON t.name = s.name WHEN NOT MATCHED THEN INSERT (name) VALUES (s.name);",
	"SELECT name, COUNT(*) FROM item WHERE name IN (?, ?) GROUP BY name ORDER BY name", "SELECT DISTINCT TOP (#) name FROM item ORDER BY name DESC",
	"CREATE TABLE [?] ([?] INT, b NVARCHAR(9) DEFAULT ?)", "CREATE INDEX [?] ON item (name) WHERE name <> ?", "DROP TABLE [?]", "ALTER TABLE item ADD [?] NVARCHAR(5) NULL",
	"EXEC sp_rename ?, ?", "EXEC sp_rename ?, ?, ?", "CREATE VIEW [?] AS SELECT ? AS [?]", "CREATE DATABASE [?]", "USE [?]", "EXEC [?] ?, ?", "EXEC(?)",
	"EXEC sp_executesql ?, ?, ?", "EXEC sp_executesql N'SELECT @a', N'@a NVARCHAR(9)?', ?", "EXEC sp_getapplock ?, 'Exclusive', 'Session', 0",
	"CREATE PROCEDURE [?] @a NVARCHAR(9) = ? AS SELECT @a", "CREATE SEQUENCE [?]", "SELECT NEXT VALUE FOR [?]", "SELECT $?", "SELECT @?", "SELECT ?x", "?",
	"-- ?\nSELECT 1", "/* ? */ SELECT 1", "SELECT [?].[?] FROM [?]", "SELECT value FROM STRING_SPLIT(?, ?)", "SELECT STRING_AGG(name, ?) FROM item", "SET LANGUAGE ?",
	"SET DATEFORMAT ?", "DECLARE @t TABLE (a NVARCHAR(3)); INSERT INTO @t VALUES (?); SELECT * FROM @t",
	"CREATE TABLE #t (a NVARCHAR(99) PRIMARY KEY); INSERT INTO #t VALUES (?), (?); SELECT * FROM #t ORDER BY a; DROP TABLE #t",
}

func someNumber(r *rand.Rand) string {
	return pickOf(r, "0", "1", "-1", "2", "3", "5", "9", "12", "31", "255", "256", "55357", "8001", "2147483647", "2147483648", "-2147483648", "9223372036854775807", "-9223372036854775807", "-9223372036854775808", "999999999999999999.9", "0.000000000000000001")
}

func pickOf(r *rand.Rand, from ...string) string { return from[r.IntN(len(from))] }

// statement is one of them with texts in it, sometimes cut, or with something put where nobody expects it.
func statement(r *rand.Rand) string {
	var b strings.Builder
	q := statements[r.IntN(len(statements))]
	if r.IntN(2) == 0 {
		q = "SELECT " + functions[r.IntN(len(functions))]
	}
	for i, c := range q {
		switch {
		case c == '#' && !strings.HasPrefix(q[i:], "#t") && !strings.HasPrefix(q[i:], "#n"):
			b.WriteString(someNumber(r))
		case c == '?':
			inside := strings.Count(q[:i], "'")%2 == 1 || i == 0 || strings.ContainsRune("[$@x", rune(q[i-1])) || strings.HasPrefix(q, "-- ") || strings.HasPrefix(q, "/* ")
			s := someText(r)
			if inside {
				if r.IntN(3) > 0 {
					s = strings.ReplaceAll(strings.ReplaceAll(s, "'", "''"), "]", "]]")
				}
				b.WriteString(s)
			} else {
				b.WriteString("N'" + strings.ReplaceAll(s, "'", "''") + "'")
			}
		default:
			b.WriteRune(c)
		}
	}
	out := b.String()
	if r.IntN(5) == 0 {
		all := []rune(out)
		at := r.IntN(len(all) + 1)
		out = string(all[:at]) + someText(r) + string(all[min(len(all), at+r.IntN(3)):])
	}
	return out
}

// utf16Of is the text, sometimes with a half of a character in it.
func utf16Of(r *rand.Rand, s string) []byte {
	b := utf16le(s)
	if r.IntN(10) == 0 && len(b) > 0 {
		binary.LittleEndian.PutUint16(b[r.IntN(len(b)/2)*2:], uint16(0xD800+r.IntN(0x800)))
	}
	return b
}

// harm puts bytes that are not UTF-8 in a text, or cuts it in the middle of a character.
func harm(r *rand.Rand, s string) string {
	for range r.IntN(3) {
		at := r.IntN(len(s) + 1)
		s = s[:at] + broken[r.IntN(len(broken))] + s[at:]
	}
	if r.IntN(4) == 0 {
		s = s[:r.IntN(len(s)+1)]
	}
	return s
}

// calling is a call with a parameter that is VARCHAR in UTF-8 or in Windows-1252, of any bytes.
func calling(r *rand.Rand, q, value string) []byte {
	b := append(slices.Clone(tdsHeaders), 0xFF, 0xFF, 10, 0, 0, 0)
	for _, s := range []string{q, "@a VARCHAR(200)"} {
		b = append(b, 0, 0, 0xE7, 0x40, 0x1F, 9, 4, 0xD0, 0, 0x34)
		b = binary.LittleEndian.AppendUint16(b, uint16(len(utf16le(s))))
		b = append(b, utf16le(s)...)
	}
	b = append(append(append(b, 2), utf16le("@a")...), 0, 0xA7, 200, 0, 9, 4, 0xD0, byte(r.IntN(2)*4), 0x34)
	b = binary.LittleEndian.AppendUint16(b, uint16(len(value)))
	return packet(3, 1, append(b, value...))
}

// asking is a statement with a parameter that came as text, of some type.
func asking(r *rand.Rand, q, value string) []byte {
	types := []uint32{0, 16, 17, 20, 21, 23, 25, 1043, 1082, 1114, 1184, 1700, 2950}
	parse := append(append([]byte{0}, q...), 0, 0, 1)
	parse = binary.BigEndian.AppendUint32(parse, types[r.IntN(len(types))])
	bind := append(binary.BigEndian.AppendUint32([]byte{0, 0, 0, 0, 0, 1}, uint32(len(value))), value...)
	var out []byte
	for _, m := range []struct {
		kind byte
		body []byte
	}{{'P', parse}, {'B', append(bind, 0, 0)}, {'E', make([]byte, 5)}, {'S', nil}} {
		out = append(binary.BigEndian.AppendUint32(append(out, m.kind), uint32(len(m.body)+4)), m.body...)
	}
	return out
}

// Any text that a client can send, whole or broken, ends at most its own connection, and not the server.
func TestAnyText(t *testing.T) {
	s, db := freshTDS(t)
	tdsDo(t, db, items)
	seed := uint64(time.Now().UnixNano())
	now := make([]string, 8)
	var done, fine atomic.Int64
	var all sync.WaitGroup
	for g := range now {
		all.Go(func() {
			r := rand.New(rand.NewPCG(seed, uint64(g)))
			var c net.Conn
			defer func() {
				if c != nil {
					c.Close()
				}
			}()
			tds := g%4 != 3
			for range 1500 {
				if c == nil {
					var err error
					if c, err = net.Dial("tcp", map[bool]string{true: s.tds, false: s.addr}[tds]); err != nil {
						return
					}
					if tds {
						database := "x"
						if r.IntN(5) == 0 {
							database = someText(r)
						}
						for _, m := range [][]byte{tdsPrelogin(), tdsLogin(database)} {
							c.SetDeadline(time.Now().Add(3 * time.Second))
							c.Write(m)
							tdsAnswer(c)
						}
					} else {
						hello := "\x00\x03\x00\x00user\x00any\x00database\x00" + map[bool]string{true: "x", false: harm(r, "x")}[r.IntN(5) > 0] + "\x00\x00"
						c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(hello)+4)), hello...))
					}
				}
				q := statement(r)
				now[g] = fmt.Sprintf("%q", q)
				c.SetDeadline(time.Now().Add(3 * time.Second))
				var err error
				switch {
				case !tds && r.IntN(4) == 0:
					v := harm(r, pickOf(r, someText(r), "2026-01-31", "2026-01-31 10:20:30+00", "-12.50", "\\x0aff")+pickOf(r, "", someText(r)))
					now[g] = fmt.Sprintf("a parameter %q", v)
					c.Write(asking(r, "SELECT $1, name FROM item WHERE name = $1", v))
					err = pgAnswer(c)
				case !tds:
					if r.IntN(4) == 0 {
						q = harm(r, q)
					}
					now[g] = fmt.Sprintf("%q", q)
					c.Write(append(append(binary.BigEndian.AppendUint32([]byte{'Q'}, uint32(len(q)+5)), q...), 0))
					err = pgAnswer(c)
				case r.IntN(4) == 0:
					q = pickOf(r, "SELECT LEFT(@a, 3), REVERSE(@a), UPPER(@a), LEN(@a)", "SELECT 1 WHERE 'a' LIKE @a OR @a LIKE '%é%'", "SELECT ISJSON(@a), TRY_CONVERT(DATETIME, @a)", "INSERT INTO item (name) VALUES (@a)", "EXEC(@a)")
					v := harm(r, someText(r)+someText(r))
					now[g] = fmt.Sprintf("%q %q", q, v)
					c.Write(calling(r, q, v[:min(len(v), 200)]))
					_, err = tdsAnswer(c)
				default:
					c.Write(packet(1, 1, append(slices.Clone(tdsHeaders), utf16Of(r, q)...)))
					var b []byte
					// A token of an error is not likely by chance with the state and the severity of the server.
					if b, err = tdsAnswer(c); err == nil && !slices.Contains(b, 0xAA) {
						fine.Add(1)
					}
				}
				done.Add(1)
				if err != nil {
					c.Close()
					c = nil
				}
			}
			now[g] = ""
		})
	}
	all.Wait()
	t.Logf("%d statements, %d without an error", done.Load(), fine.Load())
	if got, err := tryAsk(db, "SELECT 1"); err != nil || got != "1" {
		t.Errorf("%s %v, seed %d, while it did:\n%s", got, err, seed, strings.Join(now, "\n"))
		return
	}
	sound(t, s, "x")
}

// pgAnswer reads until the server waits for the next statement.
func pgAnswer(c net.Conn) error {
	for {
		head := make([]byte, 5)
		if _, err := io.ReadFull(c, head); err != nil {
			return err
		}
		if _, err := io.CopyN(io.Discard, c, int64(binary.BigEndian.Uint32(head[1:]))-4); err != nil {
			return err
		}
		if head[0] == 'Z' {
			return nil
		}
	}
}

// Each of these once stopped the server.
func TestTextsThatStoppedIt(t *testing.T) {
	_, db := freshTDS(t)
	tdsRefused(t, db, 102, "SELECT $99=")
	tdsRefused(t, db, 102, "SELECT $1")
	tdsRefused(t, db, 148, "WAITFOR DELAY '00:00:00.11é'")
	tdsRefused(t, db, 8115, "CREATE TABLE #t (id INT IDENTITY(9223372036854775807, 1), a INT); INSERT INTO #t (a) VALUES (1)")
	tdsIs(t, ask(t, db, "SELECT ISJSON(N'[trué]'), ISJSON(N'[nulé]'), TRY_CONVERT(DATETIME, N'01/02/202é', 103), SUBSTRING(N'aé', -9223372036854775808, 0)"), "0|0|<nil>|")
}
