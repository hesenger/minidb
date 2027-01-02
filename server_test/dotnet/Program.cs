// What an application in .NET does with a SQL Server, done with firecrest: check HOST,PORT [ENCRYPTION].
using System.Data;
using System.Diagnostics;
using Microsoft.Data.SqlClient;
using NHibernate;
using NHibernate.Cfg;
using NHibernate.Mapping.ByCode;
using NHibernate.Mapping.ByCode.Conformist;

var at = $"Server={args[0]};Database=x;User Id=any;Password=one;{(args.Length > 1 ? args[1] : "Encrypt=false")}";
var strict = args.Length > 1;
// With a third argument it only connects.
if (args.Length > 2)
{
    try { using var c = new SqlConnection(at + ";Connect Timeout=5;ConnectRetryCount=0"); c.Open(); Console.WriteLine("open"); }
    catch (SqlException e) { Console.WriteLine($"{e.Number}: {e.Message} {e.InnerException?.Message}"); }
    return 0;
}
// With Network.framework .NET waits for threads of the pool inside of calls that are not async.
if (strict) ThreadPool.SetMinThreads(200, 200);
var failures = 0;

void Same(object? got, object? want, string what)
{
    if (Equals(got, want)) return;
    failures++;
    Console.WriteLine($"{what}: got {got ?? "null"}, and not {want ?? "null"}");
}

void Part(string name, Action run)
{
    try { run(); }
    catch (Exception e) { failures++; Console.WriteLine($"{name}: {e.GetType().Name}: {e.Message}\n{e.StackTrace}"); }
}

SqlConnection Open(string more = "")
{
    var c = new SqlConnection(at + more);
    c.Open();
    return c;
}

SqlCommand Command(SqlConnection c, string text, SqlTransaction? tx = null, params SqlParameter[] given)
{
    var q = new SqlCommand(text, c, tx);
    q.Parameters.AddRange(given);
    return q;
}

object? One(SqlConnection c, string text, params SqlParameter[] given) { using var q = Command(c, text, null, given); return q.ExecuteScalar(); }
int Do(SqlConnection c, string text, params SqlParameter[] given) { using var q = Command(c, text, null, given); return q.ExecuteNonQuery(); }
SqlParameter P(string name, SqlDbType type, object? value) => new(name, type) { Value = value ?? DBNull.Value };

int Number(Action run)
{
    try { run(); return 0; }
    catch (SqlException e) { return e.Number; }
}

Part("connection strings", () =>
{
    foreach (var (more, works) in new[] { ("", true), (";Encrypt=Optional", true), (";Encrypt=false;TrustServerCertificate=true", true), (";Encrypt=Mandatory", false), (";Encrypt=Mandatory;TrustServerCertificate=true", false), (";Encrypt=Strict", strict), (";MultipleActiveResultSets=true", true), (";Packet Size=512", true), (";Packet Size=32767", true), (";Pooling=false", true) })
    {
        var said = "";
        var watch = Stopwatch.StartNew();
        try { using var c = Open(more + ";Connect Timeout=5;ConnectRetryCount=0"); Same(One(c, "SELECT 1"), 1, "SELECT 1"); }
        catch (Exception e) { said = e.Message; }
        Same(said == "", works, $"\"{more}\" ({said})");
        Console.WriteLine($"info {more}: {(said == "" ? "works" : said.ReplaceLineEndings(" "))} ({watch.ElapsedMilliseconds} ms)");
    }
    // There is no MARS, and the driver knows it.
    using (var c = Open(";MultipleActiveResultSets=true"))
    {
        using var first = Command(c, "SELECT 1").ExecuteReader();
        var said = "";
        try { using var second = Command(c, "SELECT 2").ExecuteReader(); } catch (InvalidOperationException e) { said = e.Message; }
        Same(said.Contains("DataReader"), true, $"a second reader ({said})");
    }
    Same(Number(() => { using var c = new SqlConnection(at.Replace("Database=x", "Database=nowhere")); c.Open(); }), 4060, "another database");
});

Part("types", () =>
{
    using var c = Open();
    Do(c, "CREATE TABLE kinds (id BIGINT PRIMARY KEY, Name TEXT, day DATE, at DATETIME, amount DECIMAL(18,2))");
    var rows = new (long, string?, DateTime?, DateTime?, decimal?)[]
    {
        (long.MinValue + 1, "", new(1, 1, 1), new(1753, 1, 1), -9999999999999999.99m),
        (0, "ção 漢字 😀", new(1999, 12, 31), new(1899, 12, 31, 23, 59, 59), 0.01m),
        (long.MaxValue, new string('é', 1500), new(9999, 12, 31), new(9999, 12, 31, 23, 59, 59), 9999999999999999.99m),
        (7, null, null, null, null),
    };
    foreach (var (id, name, day, moment, amount) in rows)
        Same(Do(c, "INSERT INTO kinds VALUES (@id, @name, @day, @at, @amount)", P("@amount", SqlDbType.Decimal, amount), P("@id", SqlDbType.BigInt, id), P("@name", SqlDbType.NVarChar, name), P("@day", SqlDbType.Date, day), P("@at", SqlDbType.DateTime, moment)), 1, "rows inserted");
    foreach (var row in rows)
    {
        using var q = Command(c, "SELECT id, Name, day, at, amount, id AS [The Id], 1 + 1 FROM kinds WHERE id = @id", null, P("id", SqlDbType.BigInt, row.Item1));
        using var r = q.ExecuteReader();
        Same(r.Read(), true, "a row");
        Same(r.GetInt64(0), row.Item1, "INT");
        Same(r.IsDBNull(1) ? null : r.GetString(1), row.Item2, "TEXT");
        Same(r.IsDBNull(2) ? null : r.GetDateTime(2), row.Item3, "DATE");
        Same(r.IsDBNull(3) ? null : r.GetDateTime(3), row.Item4, "DATETIME");
        Same(r.IsDBNull(4) ? null : r.GetDecimal(4), row.Item5, "DECIMAL");
        Same(string.Join(" ", Enumerable.Range(0, r.FieldCount).Select(i => $"{r.GetName(i)}:{r.GetDataTypeName(i)}:{r.GetFieldType(i).Name}")), "id:bigint:Int64 Name:nvarchar:String day:date:DateTime at:datetime:DateTime amount:decimal:Decimal The Id:bigint:Int64 :int:Int32", "columns");
        Same(r.Read(), false, "another row");
    }
    // As it comes, without waiting for the end of each row.
    using (var q = Command(c, "SELECT id, Name FROM kinds ORDER BY id"))
    using (var r = q.ExecuteReader(CommandBehavior.SequentialAccess))
    {
        var size = 0;
        while (r.Read()) { _ = r.GetInt64(0); if (!r.IsDBNull(1)) size += r.GetTextReader(1).ReadToEnd().Length; }
        Same(size, 1509, "texts read in pieces");
    }
    var table = new DataTable();
    using (var fill = new SqlDataAdapter(Command(c, "SELECT * FROM kinds"))) fill.Fill(table);
    Same(table.Rows.Count, 4, "rows of a DataTable");
});

// Each column comes as the type that it was declared with, as its own method reads it.
Part("declared types", () =>
{
    using var c = Open();
    Do(c, "CREATE TABLE named (i INT, b BIGINT, s SMALLINT, y TINYINT, f BIT, m MONEY, v VARCHAR(20), n NVARCHAR(4000), x NVARCHAR(MAX), h NCHAR(4), u UNIQUEIDENTIFIER, d2 DATETIME2, q SMALLDATETIME, p NUMERIC(10,3))");
    const string insert = "INSERT INTO named VALUES (@i, @b, @s, @y, @f, @m, @v, @n, @x, @h, @u, @d2, @q, @p)";
    var id = Guid.Parse("3F2504E0-4F89-11D3-9A0C-0305E82C3301");
    SqlParameter[] Given(bool some)
    {
        object? V(object v) => some ? v : null;
        return [P("@i", SqlDbType.Int, V(int.MinValue)), P("@b", SqlDbType.BigInt, V(long.MaxValue)), P("@s", SqlDbType.SmallInt, V(short.MinValue)), P("@y", SqlDbType.TinyInt, V((byte)255)), P("@f", SqlDbType.Bit, V(true)), P("@m", SqlDbType.Money, V(-99999999999999.9999m)), P("@v", SqlDbType.VarChar, V("ação")), P("@n", SqlDbType.NVarChar, V(new string('漢', 1000))), P("@x", SqlDbType.NVarChar, V(new string('é', 300))), P("@h", SqlDbType.NChar, V("ab")), P("@u", SqlDbType.UniqueIdentifier, V(id)), P("@d2", SqlDbType.DateTime2, V(new DateTime(1, 2, 3, 4, 5, 6))), P("@q", SqlDbType.SmallDateTime, V(new DateTime(2079, 6, 6, 23, 59, 0))), P("@p", SqlDbType.Decimal, V(-12.5m))];
    }
    Same(Do(c, insert, Given(true)) + Do(c, insert, Given(false)), 2, "rows");
    using (var r = Command(c, "SELECT * FROM named ORDER BY i DESC").ExecuteReader())
    {
        r.Read();
        Same(r.GetInt32(0), int.MinValue, "INT");
        Same(r.GetInt64(1), long.MaxValue, "BIGINT");
        Same(r.GetInt16(2), short.MinValue, "SMALLINT");
        Same(r.GetByte(3), (byte)255, "TINYINT");
        Same(r.GetBoolean(4), true, "BIT");
        Same(r.GetDecimal(5), -99999999999999.9999m, "MONEY");
        Same(r.GetString(6), "ação", "VARCHAR");
        Same(r.GetString(7), new string('漢', 1000), "NVARCHAR");
        Same(r.GetString(8), new string('é', 300), "NVARCHAR(MAX)");
        Same(r.GetString(9), "ab  ", "NCHAR");
        Same(r.GetGuid(10), id, "UNIQUEIDENTIFIER");
        Same(r.GetDateTime(11), new DateTime(1, 2, 3, 4, 5, 6), "DATETIME2");
        Same(r.GetDateTime(12), new DateTime(2079, 6, 6, 23, 59, 0), "SMALLDATETIME");
        Same(r.GetDecimal(13), -12.5m, "NUMERIC");
        Same(string.Join(" ", r.GetColumnSchema().Select(k => $"{k.DataTypeName}:{k.ColumnSize}")), "int:4 bigint:8 smallint:2 tinyint:1 bit:1 money:8 nvarchar:20 nvarchar:4000 nvarchar:2147483647 nchar:4 uniqueidentifier:16 datetime2:6 smalldatetime:4 decimal:9", "columns");
        Same(r.Read() && Enumerable.Range(0, r.FieldCount).All(r.IsDBNull), true, "nulls");
    }
    Same(One(c, "SELECT COUNT(*) FROM named WHERE u = @u AND f = @f", P("@u", SqlDbType.UniqueIdentifier, id), P("@f", SqlDbType.Bit, true)), 1, "an identifier");
    Same(One(c, "SELECT COUNT(*) FROM named WHERE u = @u", P("@u", SqlDbType.NVarChar, id.ToString().ToUpperInvariant())), 1, "an identifier in capitals");
    Same(One(c, "SELECT @u", P("@u", SqlDbType.UniqueIdentifier, id)), id, "an identifier back");
    Same(One(c, "SELECT i + 1 FROM named WHERE i IS NOT NULL"), int.MinValue + 1, "a calculation");
    Same(Number(() => One(c, "SELECT i - 1 FROM named")), 50000, "a calculation that does not fit");
    Same(Number(() => Do(c, "INSERT INTO named (v) VALUES ('123456789012345678901')")), 50000, "a text that does not fit");
});

Part("parameters", () =>
{
    using var c = Open();
    Do(c, "CREATE TABLE t (id INT PRIMARY KEY, name TEXT, day DATE, n INT)");
    Same(Do(c, "INSERT INTO t VALUES (1, 'a', '2026-02-01', 0), (2, 'b', '2026-11-30', 0), (3, '10', NULL, 0)"), 3, "rows");
    Same(One(c, "SELECT id FROM t WHERE name = @name AND id > @least", P("@least", SqlDbType.Int, 1), P("@unused", SqlDbType.Int, null), P("@name", SqlDbType.VarChar, "b")), 2, "named");
    Same(One(c, "SELECT COUNT(*) FROM t WHERE day > @d", P("@d", SqlDbType.NVarChar, "2026-02-01")), 1, "a date as text");
    Same(One(c, "SELECT COUNT(*) FROM t WHERE day >= @d", P("@d", SqlDbType.DateTime, new DateTime(2026, 2, 1))), 2, "a date as DATETIME");
    Same(One(c, "SELECT COUNT(*) FROM t WHERE day >= @d", P("@d", SqlDbType.DateTime2, new DateTime(2026, 2, 1))), 2, "a date as DATETIME2");
    Same(One(c, "SELECT @a + 1", P("@a", SqlDbType.TinyInt, (byte)255)), 256, "TINYINT");
    Same(One(c, "SELECT @a", P("@a", SqlDbType.Bit, true)), true, "BIT");
    Same(One(c, "SELECT @a", P("@a", SqlDbType.Money, 12.5m)), 12.5m, "MONEY");
    Same(One(c, "SELECT COUNT(*) FROM t WHERE @a IS NULL", new SqlParameter("@a", DBNull.Value)), 3, "NULL without a type");
    using var q = Command(c, "SELECT name FROM t WHERE id = @id", null, new SqlParameter("@id", SqlDbType.Int));
    q.Prepare();
    for (var i = 1; i <= 3; i++) { q.Parameters[0].Value = i; Same(q.ExecuteScalar(), new[] { "a", "b", "10" }[i - 1], "prepared"); }
});

Part("transactions", () =>
{
    using var c = Open();
    foreach (var level in new[] { IsolationLevel.ReadCommitted, IsolationLevel.ReadUncommitted, IsolationLevel.Unspecified })
    {
        using var tx = c.BeginTransaction(level);
        Command(c, "UPDATE t SET n = 1 WHERE id = 1", tx).ExecuteNonQuery();
        using var other = Open();
        Same(One(other, "SELECT n FROM t WHERE id = 1"), 0, "what is not committed");
        Same(Command(c, "SELECT @@TRANCOUNT", tx).ExecuteScalar(), 1, "@@TRANCOUNT");
        tx.Rollback();
    }
    Same(Number(() => c.BeginTransaction(IsolationLevel.Serializable)), 50000, "SERIALIZABLE");
    using (var tx = c.BeginTransaction())
    {
        Command(c, "UPDATE t SET n = 2 WHERE id = 1", tx).ExecuteNonQuery();
        tx.Commit();
    }
    Same(One(c, "SELECT n FROM t WHERE id = 1"), 2, "committed");
    // An error that undid the transaction is known by the driver.
    using (var tx = c.BeginTransaction())
    {
        Command(c, "SET XACT_ABORT ON", tx).ExecuteNonQuery();
        Same(Number(() => Command(c, "INSERT INTO t VALUES (1, '', NULL, 0)", tx).ExecuteNonQuery()), 2627, "a key twice");
        Same(tx.Connection, null, "the connection of a transaction that ended");
    }
    Same(One(c, "SELECT @@TRANCOUNT"), 0, "@@TRANCOUNT");
    // One that is left open ends with Dispose.
    using (var tx = c.BeginTransaction()) Command(c, "UPDATE t SET n = 3", tx).ExecuteNonQuery();
    Same(One(c, "SELECT SUM(n) FROM t"), 2, "after Dispose");
});

Part("errors", () =>
{
    using var c = Open();
    var spid = One(c, "SELECT @@SPID");
    foreach (var (text, number) in new[] { ("SELEC 1", 2812), ("SELECT * FROM nowhere", 208), ("SELECT nothing FROM t", 207), ("INSERT INTO t VALUES (1, '', NULL, 0)", 2627), ("SELECT 1 / 0", 8134), ("EXEC nothing", 2812) })
        Same(Number(() => One(c, text)), number, text);
    Same(Number(() => { using var q = new SqlCommand("a_procedure", c) { CommandType = CommandType.StoredProcedure }; q.ExecuteNonQuery(); }), 2812, "a procedure");
    Same(c.State, ConnectionState.Open, "the connection");
    Same(One(c, "SELECT @@SPID"), spid, "the connection");
    using (var two = Command(c, "SELECT 1; SELECT 2 UNION ALL SELECT 3").ExecuteReader())
    {
        Same(two.Read() && two.GetInt32(0) == 1 && two.NextResult() && two.Read() && two.Read() && two.GetInt32(0) == 3 && !two.NextResult(), true, "two results");
    }
});

Part("output parameters", () =>
{
    using var c = Open();
    Command(c, "CREATE PROCEDURE split_sale @saleId INT, @First INT OUTPUT, @SECOND NVARCHAR(50) OUTPUT, @third DECIMAL(9,2) = NULL OUTPUT AS SET @first = @saleId * 2; SET @second = N'sale ' + CAST(@saleId AS NVARCHAR(10)); SET @third = @third + 1; RETURN 7").ExecuteNonQuery();
    // SqlClient looks for the names exactly as it sent them, and only leaves the values out when it does not find them.
    foreach (var (id, first, second, third) in new[] { ("@saleId", "@First", "@SECOND", "@third"), ("@SALEID", "@FIRST", "@second", "@THIRD"), ("@saleid", "@first", "@Second", "@Third"), ("saleId", "First", "SECOND", "third") })
    {
        using var q = new SqlCommand("split_sale", c) { CommandType = CommandType.StoredProcedure };
        q.Parameters.Add(P(id, SqlDbType.Int, 21));
        q.Parameters.Add(new SqlParameter(second, SqlDbType.NVarChar, 50) { Direction = ParameterDirection.Output });
        q.Parameters.Add(new SqlParameter(first, SqlDbType.Int) { Direction = ParameterDirection.Output });
        q.Parameters.Add(new SqlParameter(third, SqlDbType.Decimal) { Direction = ParameterDirection.InputOutput, Precision = 9, Scale = 2, Value = 1.5m });
        q.Parameters.Add(new SqlParameter("@RETURN_VALUE", SqlDbType.Int) { Direction = ParameterDirection.ReturnValue });
        q.ExecuteNonQuery();
        Same((q.Parameters[first].Value, q.Parameters[second].Value, q.Parameters[third].Value, q.Parameters["@RETURN_VALUE"].Value), ((object)42, (object)"sale 21", (object)2.5m, (object)7), "a procedure with " + first);

        // With parameters a text goes through sp_executesql.
        using var text = new SqlCommand("SET @FIRST = @saleID * 3; SET @second = N'é'; SELECT @first", c);
        foreach (var name in new[] { id, first, second }) text.Parameters.Add(name == id ? P(name, SqlDbType.Int, 5) : new SqlParameter(name, name == first ? SqlDbType.Int : SqlDbType.NVarChar, 50) { Direction = ParameterDirection.Output });
        Same((text.ExecuteScalar(), text.Parameters[first].Value, text.Parameters[second].Value), ((object)15, (object)15, (object)"é"), "a text with " + first);
    }
    // By hand, with the values going from the one inside to the one outside.
    using var inside = new SqlCommand("EXEC sp_executesql N'SET @Inner = @Value + 1', N'@INNER INT OUTPUT, @value INT', @inner = @Outer OUTPUT, @VALUE = 4", c);
    inside.Parameters.Add(new SqlParameter("@OUTER", SqlDbType.Int) { Direction = ParameterDirection.Output });
    inside.ExecuteNonQuery();
    Same(inside.Parameters["@OUTER"].Value, 5, "sp_executesql");
});

Part("pool", () =>
{
    object? spid;
    var one = ";Max Pool Size=1;Application Name=pool";
    using (var c = Open(one))
    {
        spid = One(c, "SELECT @@SPID");
        Do(c, "SET LOCK_TIMEOUT 77; SET XACT_ABORT ON; BEGIN TRAN; UPDATE t SET n = 50");
    }
    using (var c = Open(one))
    {
        Same(One(c, "SELECT @@SPID"), spid, "the same connection");
        Same(One(c, "SELECT @@LOCK_TIMEOUT"), -1, "LOCK_TIMEOUT");
        Same(One(c, "SELECT @@TRANCOUNT"), 0, "@@TRANCOUNT");
        Same(One(c, "SELECT SUM(n) FROM t"), 2, "what was left open");
    }
});

Part("many connections", () =>
{
    Parallel.For(0, 100, new ParallelOptions { MaxDegreeOfParallelism = 90 }, i =>
    {
        for (var n = 0; n < 10; n++) { using var c = Open(";Max Pool Size=90"); Same(One(c, "SELECT @i * 2", P("@i", SqlDbType.Int, i)), 2 * i, "many"); }
    });
    SqlConnection.ClearAllPools();
});

Part("timeouts and cancel", () =>
{
    using var c = Open();
    using (var tx = c.BeginTransaction())
    {
        for (var i = 0; i < 20; i++)
            Command(c, "INSERT INTO big VALUES " + string.Join(", ", Enumerable.Range(i * 1000, 1000).Select(k => $"({k}, {k % 1000})")), tx).ExecuteNonQuery();
        tx.Commit();
    }
    var spid = One(c, "SELECT @@SPID");
    const string slow = "SELECT COUNT(*) FROM big a JOIN big b ON a.id + b.id < a.n JOIN big d ON d.id + b.id < a.n";
    const string rows = "SELECT a.id, b.id FROM big a JOIN big b ON a.id + b.id >= 0";
    var watch = Stopwatch.StartNew();
    // Network.framework, which .NET uses for TLS 1.3 on macOS, has no time limit in calls that are not async.
    // It also keeps much of an answer that no one has read yet, which takes longer to throw away on a busy machine.
    var waits = strict && OperatingSystem.IsMacOS();
    Same(Number(() => { using var q = Command(c, slow); q.CommandTimeout = 1; if (waits) q.ExecuteScalarAsync().GetAwaiter().GetResult(); else q.ExecuteScalar(); }), -2, "a timeout");
    Same(watch.ElapsedMilliseconds < (waits ? 15000 : 3000), true, $"{watch.ElapsedMilliseconds} ms");
    Same(One(c, "SELECT @@SPID"), spid, "the connection after a timeout");
    foreach (var text in new[] { slow, rows })
    {
        using var stop = new CancellationTokenSource(300);
        watch.Restart();
        var cancelled = false;
        try { using var q = Command(c, text); using var r = q.ExecuteReaderAsync(stop.Token).GetAwaiter().GetResult(); while (r.ReadAsync(stop.Token).GetAwaiter().GetResult()) { } }
        catch (Exception e) when (e is SqlException or OperationCanceledException) { cancelled = true; }
        Same(cancelled && watch.ElapsedMilliseconds < (waits ? 15000 : 2000), true, $"cancelled {cancelled} in {watch.ElapsedMilliseconds} ms");
        Same(One(c, "SELECT @@SPID"), spid, "the connection after a cancel");
    }
    for (var i = 0; i < 20; i++)
    {
        using (var q = Command(c, rows)) using (var r = q.ExecuteReader()) { r.Read(); q.Cancel(); }
        Same(One(c, "SELECT @@SPID"), spid, "the connection after the first row");
    }
    var count = 0;
    using (var q = Command(c, "SELECT id, n FROM big ORDER BY id")) using (var r = q.ExecuteReader()) while (r.Read()) { Same(r.GetInt32(0), count, "a row"); count++; }
    Same(count, 20000, "rows");
});

Part("NHibernate", () =>
{
    var config = new Configuration();
    config.DataBaseIntegration(d => { d.ConnectionString = at; d.Dialect<NHibernate.Dialect.MsSql2012Dialect>(); d.Driver<NHibernate.Driver.MicrosoftDataSqlClientDriver>(); d.BatchSize = 20; d.KeywordsAutoImport = Hbm2DDLKeyWords.None; });
    var mapper = new ModelMapper();
    mapper.AddMapping<PersonMap>();
    config.AddMapping(mapper.CompileMappingForAllExplicitlyAddedEntities());
    using var factory = config.BuildSessionFactory();
    using (var s = factory.OpenSession())
    using (var tx = s.BeginTransaction(IsolationLevel.ReadCommitted))
    {
        for (var i = 1; i <= 5; i++) s.Save(new Person { Id = i, Name = "person " + i, Born = new DateTime(1990, 1, i), Balance = i * 1.5m, Active = i % 2 == 0, Code = new Guid(i, 2, 3, new byte[8]), Visits = i * 10, Boss = i > 1 ? s.Load<Person>(1L) : null });
        tx.Commit();
    }
    void Query(string what, Func<ISession, object?> run, object? want)
    {
        try { using var s = factory.OpenSession(); Same(run(s), want, "NHibernate " + what); }
        catch (Exception e) { failures++; Console.WriteLine($"NHibernate {what}: {e.Message} {e.InnerException?.Message}"); }
    }
    Query("Get", s => s.Get<Person>(3L).Name, "person 3");
    Query("lazy", s => s.Get<Person>(3L).Boss!.Name, "person 1");
    Query("LINQ", s => s.Query<Person>().Where(p => p.Balance > 2m && p.Name.StartsWith("person")).OrderByDescending(p => p.Born).Select(p => p.Id).ToList()[0], 5L);
    Query("Count", s => s.Query<Person>().Count(p => p.Boss != null), 4);
    Query("bool, Guid and int", s => { var p = s.Query<Person>().Single(p => p.Active && p.Code == new Guid(4, 2, 3, new byte[8])); return (p.Id, p.Visits, p.Code); }, (4L, 40, new Guid(4, 2, 3, new byte[8])));
    Query("sum of int", s => s.Query<Person>().Where(p => !p.Active).Sum(p => p.Visits), 90);
    Query("HQL", s => s.CreateQuery("select sum(p.Balance) from Person p where p.Born >= :from").SetDateTime("from", new DateTime(1990, 1, 4)).UniqueResult(), 13.5m);
    Query("fetch", s => s.Query<Person>().Where(p => p.Id == 2).Select(p => p.Boss!.Name).Single(), "person 1");
    Query("SQL", s => s.CreateSQLQuery("SELECT COUNT(*) FROM Person WHERE Id > :id").SetInt64("id", 2).UniqueResult(), 3);
    Query("change", s => { using var tx = s.BeginTransaction(); s.Get<Person>(4L).Name = "other"; s.Delete(s.Get<Person>(5L)); tx.Commit(); return s.Query<Person>().Count(p => p.Name == "other"); }, 1);
});

Console.WriteLine(failures == 0 ? "ok" : $"{failures} failures");
return failures == 0 ? 0 : 1;

public class Person
{
    public virtual long Id { get; set; }
    public virtual string Name { get; set; } = "";
    public virtual DateTime Born { get; set; }
    public virtual decimal Balance { get; set; }
    public virtual bool Active { get; set; }
    public virtual Guid Code { get; set; }
    public virtual int Visits { get; set; }
    public virtual Person? Boss { get; set; }
}

public class PersonMap : ClassMapping<Person>
{
    public PersonMap()
    {
        Id(p => p.Id, m => m.Generator(Generators.Assigned));
        Property(p => p.Name);
        Property(p => p.Born);
        Property(p => p.Balance);
        Property(p => p.Active);
        Property(p => p.Code);
        Property(p => p.Visits);
        ManyToOne(p => p.Boss, m => m.Column("BossId"));
    }
}
