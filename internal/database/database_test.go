package database

import (
	"context"
	"crypto/x509"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"clipp-relay/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CLIPP_TEST_MIGRATION_CONFIG and CLIPP_TEST_SERVING_CONFIG must point at the
// same explicitly disposable, local database named clipp_ticket02_*. The
// migration identity must own CREATE and the serving identity must be read-only.
func fixture(t *testing.T) (config.Config, config.Material, config.Material) {
	t.Helper()
	migrationPath := os.Getenv("CLIPP_TEST_MIGRATION_CONFIG")
	servingPath := os.Getenv("CLIPP_TEST_SERVING_CONFIG")
	if migrationPath == "" || servingPath == "" {
		t.Skip("real PostgreSQL fixture not configured")
	}
	c, e := config.Load(migrationPath)
	if e != nil {
		t.Fatal(e)
	}
	s, e := config.Load(servingPath)
	if e != nil {
		t.Fatal(e)
	}
	if c.Database.Host != "localhost" || !strings.HasPrefix(c.Database.Name, "clipp_ticket02_") || c.Database.Name != s.Database.Name || c.Database.Port != s.Database.Port {
		t.Fatal("fixture must be isolated local clipp_ticket02_* database")
	}
	mm, e := c.ReadMaterial()
	if e != nil {
		t.Fatal(e)
	}
	sm, e := s.ReadMaterial()
	if e != nil {
		t.Fatal(e)
	}
	return c, mm, sm
}

// The serving runtime owns one bounded work budget even when independent
// account, quota and cleanup callers enter it at the same time.
func TestRuntimeWorkAdmissionIsSharedAndRejectsOverflow(t *testing.T) {
	runtime := NewRuntime(nil)
	releases := make([]func(), 0, 64)
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for range 64 {
		ctx, release, err := runtime.StartUnit(context.Background())
		if err != nil || ctx.Err() != nil {
			t.Fatalf("admitted work: context=%v err=%v", ctx, err)
		}
		releases = append(releases, release)
	}
	start := time.Now()
	if _, _, err := runtime.StartUnit(context.Background()); !errors.Is(err, ErrWorkUnavailable) || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("overflow admission was not promptly rejected: %v", err)
	}
	for _, release := range releases {
		release()
		release()
	}
	if _, release, err := runtime.StartUnit(context.Background()); err != nil {
		t.Fatalf("capacity did not recover after release: %v", err)
	} else {
		release()
	}
}

func TestRuntimeRowRowsAndTransactionRetainWorkUntilCompletion(t *testing.T) {
	c, _, sm := fixture(t)
	p, err := NewPool(context.Background(), c, sm, false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	runtime := NewRuntime(p)
	releases := make([]func(), 0, 63)
	for range 63 {
		_, release, err := runtime.StartUnit(context.Background())
		if err != nil {
			t.Fatalf("could not reserve runtime admission: %v", err)
		}
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	ctx := context.Background()
	assertFull := func() {
		var n int
		if err := runtime.QueryRow(ctx, "SELECT 1").Scan(&n); !errors.Is(err, ErrWorkUnavailable) {
			t.Fatalf("work admitted while a result or transaction owned the last slot: %v", err)
		}
	}
	tx, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	assertFull()
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := runtime.Query(ctx, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	assertFull()
	rows.Close()
	row := runtime.QueryRow(ctx, "SELECT 1")
	assertFull()
	var n int
	if err := row.Scan(&n); err != nil || n != 1 {
		t.Fatalf("row did not complete: %d %v", n, err)
	}
	if err := runtime.QueryRow(ctx, "SELECT 1").Scan(&n); err != nil || n != 1 {
		t.Fatalf("released work did not recover: %d %v", n, err)
	}
}

func TestRuntimeTransactionHonorsStatementAndOperationContexts(t *testing.T) {
	c, _, sm := fixture(t)
	p, err := NewPool(context.Background(), c, sm, false)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	runtime := NewRuntime(p)
	for _, operation := range []string{"exec", "query", "row"} {
		t.Run(operation, func(t *testing.T) {
			tx, err := runtime.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			short, cancel := context.WithTimeout(context.Background(), 70*time.Millisecond)
			defer cancel()
			start := time.Now()
			switch operation {
			case "exec":
				_, err = tx.Exec(short, "SELECT pg_sleep(0.4)")
			case "query":
				var rows pgx.Rows
				rows, err = tx.Query(short, "SELECT 1 FROM pg_sleep(0.4)")
				if err == nil {
					rows.Next()
					err = rows.Err()
					rows.Close()
				}
			case "row":
				var n int
				err = tx.QueryRow(short, "SELECT 1 FROM pg_sleep(0.4)").Scan(&n)
			}
			if err == nil || time.Since(start) > 300*time.Millisecond {
				t.Fatalf("short statement deadline ignored: %v after %s", err, time.Since(start))
			}
		})
	}
	tx, err := runtime.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	commitCtx, cancelCommit := context.WithCancel(context.Background())
	cancelCommit()
	if err := tx.Commit(commitCtx); err == nil {
		t.Fatal("commit ignored caller cancellation")
	}
	parent, cancelParent := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelParent()
	tx, err = runtime.Begin(parent)
	if err != nil {
		t.Fatal(err)
	}
	<-parent.Done()
	start := time.Now()
	var n int
	if err := tx.QueryRow(context.Background(), "SELECT 1").Scan(&n); err == nil || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("unit deadline ignored by later statement: %v after %s", err, time.Since(start))
	}
	start = time.Now()
	if err := tx.Rollback(context.Background()); err == nil || time.Since(start) > 300*time.Millisecond {
		t.Fatalf("rollback ignored expired unit: %v after %s", err, time.Since(start))
	}
	if err := runtime.QueryRow(context.Background(), "SELECT 1").Scan(&n); err != nil || n != 1 {
		t.Fatalf("pool did not recover after canceled rollback: %d %v", n, err)
	}
}

func TestTLSWrongHostnameAndUntrustedCAFailClosed(t *testing.T) {
	c, _, sm := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	for _, kind := range []string{"hostname", "ca"} {
		pc, e := poolConfig(c, sm, false)
		if e != nil {
			t.Fatal(e)
		}
		if len(pc.ConnConfig.Fallbacks) != 0 || pc.ConnConfig.TLSConfig == nil {
			t.Fatal("TLS fallback configured")
		}
		if kind == "hostname" {
			pc.ConnConfig.TLSConfig.ServerName = "wrong.example"
		} else {
			pc.ConnConfig.TLSConfig.RootCAs = x509.NewCertPool()
		}
		p, e := pgxpool.NewWithConfig(ctx, pc)
		if e != nil {
			t.Fatal(e)
		}
		err := p.Ping(ctx)
		p.Close()
		if err == nil {
			t.Fatalf("%s mismatch connected", kind)
		}
	}
}

func TestMigrationAndServingAgainstRealPostgres(t *testing.T) {
	c, mm, sm := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	p, e := NewPool(ctx, c, mm, true)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	// The fixture is intentionally disposable. Reset only this owned test table.
	if _, e = p.Exec(ctx, "DROP TABLE IF EXISTS public.oauth_issuer_state, public.recovery_runs, public.weekly_relay_usage, public.cleanup_breach_record, public.native_access_tokens, public.native_refresh_generations, public.native_login_grants, public.native_authorization_codes, public.deletion_operations, public.deletion_capacity, public.retained_quota_usage, public.weekly_quota_usage, public.relay_access_tokens, public.refresh_generations, public.login_grants, public.authorization_codes, public.portal_sessions, public.authorization_transactions, public.audit_events, public.accounts, public.quota_plans, public.schema_migrations CASCADE; DROP FUNCTION IF EXISTS public.enforce_assigned_plan_allowance(), public.clear_native_login_grant_recovery() CASCADE"); e != nil {
		t.Fatal(e)
	}
	if e = Migrate(ctx, p); e != nil {
		t.Fatal(e)
	}
	if e = VerifySchema(ctx, p); e != nil {
		t.Fatalf("fresh installation: %v", e)
	}
	var flowTable, migration15, migration16 bool
	if e = p.QueryRow(ctx, `SELECT to_regclass('public.authorization_transactions') IS NOT NULL`).Scan(&flowTable); e != nil || flowTable {
		t.Fatalf("RAM-only continuation table survives migration: %v %v", flowTable, e)
	}
	if e = p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.schema_migrations WHERE revision=15)`).Scan(&migration15); e != nil || !migration15 {
		t.Fatalf("native Fosite grant migration missing: %v %v", migration15, e)
	}
	if e = p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.schema_migrations WHERE revision=16) AND to_regclass('public.oauth_issuer_state') IS NOT NULL`).Scan(&migration16); e != nil || !migration16 {
		t.Fatalf("recoverable native issuer reset schema missing: %v %v", migration16, e)
	}
	if _, e = p.Exec(ctx, "DROP TABLE IF EXISTS public.oauth_issuer_state, public.recovery_runs, public.weekly_relay_usage, public.cleanup_breach_record, public.native_access_tokens, public.native_refresh_generations, public.native_login_grants, public.native_authorization_codes, public.deletion_operations, public.deletion_capacity, public.retained_quota_usage, public.weekly_quota_usage, public.relay_access_tokens, public.refresh_generations, public.login_grants, public.authorization_codes, public.portal_sessions, public.authorization_transactions, public.audit_events, public.accounts, public.quota_plans, public.schema_migrations CASCADE; DROP FUNCTION IF EXISTS public.enforce_assigned_plan_allowance(), public.clear_native_login_grant_recovery() CASCADE"); e != nil {
		t.Fatal(e)
	}
	// Original prepaid installs require explicit offline migration. A failed
	// cutover must leave both old accounting representations intact.
	if e = migrate(ctx, p, migrations[:10]); e != nil {
		t.Fatal(e)
	}
	if e = VerifySchema(ctx, p); e == nil {
		t.Fatal("new binary accepted prepaid schema")
	}
	if _, e = p.Exec(ctx, `INSERT INTO public.accounts(id,issuer,subject,email,email_verified,validated_at,created_at,last_portal_login_at,status,plan_id,credential_generation) VALUES('11111111-1111-4111-8111-111111111111','https://accounts.google.com','migration-owner','migration@example.test',true,clock_timestamp(),clock_timestamp(),clock_timestamp(),'Active','6dd09395-51a0-451c-96b3-716e6038e870',7);
INSERT INTO public.weekly_quota_usage VALUES('11111111-1111-4111-8111-111111111111',date_trunc('week',clock_timestamp() AT TIME ZONE 'UTC')::date,65536,1,'22222222-2222-4222-8222-222222222222',65536);
INSERT INTO public.retained_quota_usage VALUES(1,decode(repeat('ab',32),'hex'),date_trunc('week',clock_timestamp() AT TIME ZONE 'UTC')::date,65536);
INSERT INTO public.audit_events(id,occurred_at,event,account_id) VALUES('33333333-3333-4333-8333-333333333333',clock_timestamp(),'account_created','11111111-1111-4111-8111-111111111111')`); e != nil {
		t.Fatal(e)
	}
	if e = migrate(ctx, p, migrations[:12]); e != nil {
		t.Fatal(e)
	}
	if _, e = p.Exec(ctx, `UPDATE public.accounts SET recovery_review_hold=true WHERE id='11111111-1111-4111-8111-111111111111';
 INSERT INTO public.weekly_relay_usage VALUES('11111111-1111-4111-8111-111111111111',date_trunc('week',clock_timestamp() AT TIME ZONE 'UTC')::date,67890,1,'22222222-2222-4222-8222-222222222222',67890);
 INSERT INTO public.login_grants(id,account_id,credential_generation,client_type,created_at,last_used_at,idle_expires_at,absolute_expires_at) VALUES('44444444-4444-4444-8444-444444444444','11111111-1111-4111-8111-111111111111',7,'android',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '1 day',clock_timestamp()+interval '2 days');
 INSERT INTO public.authorization_codes(credential_digest,pepper_version,account_id,credential_generation,client_type,redirect_uri,challenge,issued_at,expires_at) VALUES(decode(repeat('11',32),'hex'),1,'11111111-1111-4111-8111-111111111111',7,'android','clipp-relay://oauth/callback',repeat('a',43),clock_timestamp(),clock_timestamp()+interval '5 minutes');
 INSERT INTO public.refresh_generations(credential_digest,pepper_version,grant_id,generation,issued_at) VALUES(decode(repeat('22',32),'hex'),1,'44444444-4444-4444-8444-444444444444',1,clock_timestamp());
 INSERT INTO public.relay_access_tokens(credential_digest,pepper_version,grant_id,issued_at,expires_at) VALUES(decode(repeat('33',32),'hex'),1,'44444444-4444-4444-8444-444444444444',clock_timestamp(),clock_timestamp()+interval '15 minutes');
 INSERT INTO public.recovery_runs(run_id,source,target,schema_revision,journal_head) VALUES('55555555-5555-4555-8555-555555555555','backup','target',12,'{}')`); e != nil {
		t.Fatal(e)
	}

	// Revision 13 is the transactional prepaid quota cutover. Keep failure
	// injection pinned to that step even as later migrations are appended.
	broken := append([]migration{}, migrations...)
	cutoverFound := false
	for i := range broken {
		if broken[i].revision == 13 {
			broken[i].sql += "; SELECT 1/0"
			cutoverFound = true
			break
		}
	}
	if !cutoverFound {
		t.Fatal("revision 13 cutover migration missing")
	}
	if e = migrate(ctx, p, broken); e == nil {
		t.Fatal("failed cutover succeeded")
	}
	var retained, prepaid int64
	if e = p.QueryRow(ctx, `SELECT (SELECT committed_bytes FROM public.retained_quota_usage),(SELECT committed_bytes FROM public.weekly_quota_usage)`).Scan(&retained, &prepaid); e != nil || retained != 65536 || prepaid != 65536 {
		t.Fatalf("partial cutover: %d %d %v", retained, prepaid, e)
	}
	// An initialized revision 16 installation upgrades without invalidating a
	// usable native credential or replacing its signing-key binding.
	if e = migrate(ctx, p, migrations[:16]); e != nil {
		t.Fatal(e)
	}
	if _, e = p.Exec(ctx, `INSERT INTO public.oauth_issuer_state(key_id,reset_completed_at) VALUES(decode(repeat('aa',32),'hex'),clock_timestamp());
		INSERT INTO public.native_login_grants(id,account_id,credential_generation,client_type,created_at,last_used_at,idle_expires_at,absolute_expires_at)
		VALUES('66666666-6666-4666-8666-666666666666','11111111-1111-4111-8111-111111111111',7,'android',clock_timestamp(),clock_timestamp(),clock_timestamp()+interval '30 days',clock_timestamp()+interval '180 days');
		INSERT INTO public.native_refresh_generations(credential_digest,grant_id,generation,issued_at)
		VALUES(decode(repeat('bb',32),'hex'),'66666666-6666-4666-8666-666666666666',1,clock_timestamp())`); e != nil {
		t.Fatal(e)
	}
	// Simulate a version 1 receipt before exercising the revision 18 upgrade.
	if e = migrate(ctx, p, migrations[:17]); e != nil {
		t.Fatal(e)
	}
	if _, e = p.Exec(ctx, `UPDATE public.native_refresh_generations SET recovery_exchange_id=decode(repeat('cc',32),'hex')
		WHERE grant_id='66666666-6666-4666-8666-666666666666' AND generation=1;
		UPDATE public.native_login_grants SET recovery_secret_digest=decode(repeat('dd',32),'hex'),
		recovery_exchange_id=decode(repeat('cc',32),'hex'),recovery_source_digest=decode(repeat('ee',32),'hex'),
		recovery_proof_digest=decode(repeat('ff',32),'hex'),recovery_sealed_tokens=decode(repeat('ab',64),'hex'),
		recovery_access_expires_at=clock_timestamp()+interval '15 minutes'
		WHERE id='66666666-6666-4666-8666-666666666666'`); e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			other, err := NewPool(ctx, c, mm, true)
			if err != nil {
				errs <- err
				return
			}
			defer other.Close()
			errs <- Migrate(ctx, other)
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent runner: %v", e)
		}
	}
	if e = Migrate(ctx, p); e != nil {
		t.Fatalf("idempotent migration: %v", e)
	}
	legacy, err := p.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = verifySchemaHistory(ctx, legacy, migrations[:10]); err == nil {
		t.Fatal("old prepaid verifier accepted observed schema")
	}
	legacy.Release()
	var obsolete bool
	if e = p.QueryRow(ctx, `SELECT to_regclass('public.weekly_quota_usage') IS NOT NULL`).Scan(&obsolete); e != nil || obsolete {
		t.Fatalf("prepaid table survives: %v %v", obsolete, e)
	}
	var preserved bool
	if e = p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.oauth_issuer_state WHERE key_id=decode(repeat('aa',32),'hex'))
		 AND EXISTS (SELECT 1 FROM public.native_login_grants g JOIN public.native_refresh_generations f ON f.grant_id=g.id
		  WHERE g.id='66666666-6666-4666-8666-666666666666' AND g.terminated_at IS NULL AND g.recovery_secret_digest IS NULL
		  AND g.recovery_device_key IS NULL AND g.recovery_deadline IS NULL
		  AND g.recovery_sealed_tokens IS NULL AND g.recovery_proof_digest IS NULL
		  AND g.current_refresh_generation=f.generation AND f.consumed_at IS NULL
		  AND f.recovery_exchange_id=decode(repeat('cc',32),'hex')
		  AND f.credential_digest=decode(repeat('bb',32),'hex'))`).Scan(&preserved); e != nil || !preserved {
		t.Fatalf("additive recovery migration changed the initialized issuer or usable grant: %v, preserved=%v", e, preserved)
	}
	if e = p.QueryRow(ctx, `SELECT (SELECT count(*)=0 FROM public.retained_quota_usage) AND EXISTS(SELECT 1 FROM public.accounts WHERE credential_generation=7 AND subject='migration-owner') AND EXISTS(SELECT 1 FROM public.audit_events WHERE id='33333333-3333-4333-8333-333333333333')`).Scan(&preserved); e != nil || !preserved {
		t.Fatalf("reset/preservation: %v %v", preserved, e)
	}
	if e = p.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM public.weekly_relay_usage WHERE recorded_bytes=67890 AND sequence=1 AND latest_delta_bytes=67890) AND EXISTS(SELECT 1 FROM public.accounts WHERE recovery_review_hold) AND NOT EXISTS(SELECT 1 FROM public.login_grants WHERE credential_generation=7) AND NOT EXISTS(SELECT 1 FROM public.authorization_codes) AND NOT EXISTS(SELECT 1 FROM public.refresh_generations) AND NOT EXISTS(SELECT 1 FROM public.relay_access_tokens) AND EXISTS(SELECT 1 FROM public.recovery_runs WHERE schema_revision=12)`).Scan(&preserved); e != nil || !preserved {
		t.Fatalf("cutover did not retain service data and invalidate legacy credentials: %v %v", preserved, e)
	}
	if _, e = p.Exec(ctx, `DELETE FROM public.weekly_relay_usage WHERE account_id='11111111-1111-4111-8111-111111111111'`); e != nil {
		t.Fatal(e)
	}
	if _, e = p.Exec(ctx, `INSERT INTO public.weekly_relay_usage VALUES('11111111-1111-4111-8111-111111111111',date_trunc('week',clock_timestamp() AT TIME ZONE 'UTC')::date,12345,1,'22222222-2222-4222-8222-222222222222',12345)`); e != nil {
		t.Fatal(e)
	}
	if e = Migrate(ctx, p); e != nil {
		t.Fatal(e)
	}
	var recorded int64
	if e = p.QueryRow(ctx, `SELECT recorded_bytes FROM public.weekly_relay_usage`).Scan(&recorded); e != nil || recorded != 12345 {
		t.Fatalf("rerun lost recorded usage: %d %v", recorded, e)
	}
	if _, e = p.Exec(ctx, `INSERT INTO public.accounts(id,issuer,subject,email,email_verified,validated_at,created_at) VALUES('11111111-1111-4111-8111-111111111111',NULL,'missing-issuer','issuer@example.test',true,clock_timestamp(),clock_timestamp())`); e == nil {
		t.Fatal("live account accepted NULL issuer")
	}
	if _, e = p.Exec(ctx, "GRANT SELECT ON public.schema_migrations, public.weekly_relay_usage TO "+(pgx.Identifier{sm.DBUsername}).Sanitize()); e != nil {
		t.Fatal(e)
	}
	sp, e := NewPool(ctx, c, sm, false)
	if e != nil {
		t.Fatal(e)
	}
	defer sp.Close()
	if e = VerifyServing(ctx, sp); e != nil {
		t.Fatalf("serving schema/role verification: %v", e)
	}
	var durable int64
	var seq int64
	var op string
	if e = sp.QueryRow(ctx, `SELECT recorded_bytes,sequence,latest_operation_id FROM public.weekly_relay_usage`).Scan(&durable, &seq, &op); e != nil || durable != 12345 || seq != 1 || op != "22222222-2222-4222-8222-222222222222" {
		t.Fatalf("startup lost recorded receipt: %d %d %s %v", durable, seq, op, e)
	}
	if sp.Stat().MaxConns() != 8 {
		t.Fatalf("runtime pool max = %d", sp.Stat().MaxConns())
	}
	var statement, lock, idle string
	if e = sp.QueryRow(ctx, "SELECT current_setting('statement_timeout'),current_setting('lock_timeout'),current_setting('idle_in_transaction_session_timeout')").Scan(&statement, &lock, &idle); e != nil || statement != "2s" || lock != "250ms" || idle != "5s" {
		t.Fatalf("runtime SQL budgets = %q %q %q: %v", statement, lock, idle, e)
	}
	borrowed := make([]*pgxpool.Conn, 0, 8)
	for i := 0; i < 8; i++ {
		conn, err := sp.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		borrowed = append(borrowed, conn)
	}
	start := time.Now()
	_, e = NewRuntime(sp).Exec(ctx, "SELECT 1")
	for _, conn := range borrowed {
		conn.Release()
	}
	if !errors.Is(e, ErrPoolUnavailable) || time.Since(start) > time.Second {
		t.Fatalf("pool acquisition was not bounded: %v", e)
	}
	if _, e = sp.Exec(ctx, "CREATE TABLE public.serving_must_not_create (id integer)"); e == nil {
		t.Fatal("serving role unexpectedly has DDL authority")
	}
	if _, e = sp.Exec(ctx, "CREATE TEMP TABLE serving_must_not_create_temp (id integer)"); e == nil {
		t.Fatal("serving role unexpectedly has TEMP authority")
	}
	steps := append(append([]migration{}, migrations...), migration{ExpectedRevision + 1, "CREATE TABLE public.rollback_probe(id integer); SELECT 1/0"})
	if e = migrate(ctx, p, steps); e == nil {
		t.Fatal("failed migration reported success")
	}
	var exists bool
	if e = p.QueryRow(ctx, "SELECT to_regclass('public.rollback_probe') IS NOT NULL").Scan(&exists); e != nil || exists {
		t.Fatalf("failed transaction left DDL: %v, %v", exists, e)
	}
	if _, e = p.Exec(ctx, "UPDATE public.schema_migrations SET checksum = repeat('0',64) WHERE revision=1"); e != nil {
		t.Fatal(e)
	}
	if e = Migrate(ctx, p); e == nil {
		t.Fatal("changed checksum accepted")
	}
	if e = VerifyServing(ctx, sp); e == nil {
		t.Fatal("serving accepted changed checksum")
	}
	if _, e = p.Exec(ctx, "UPDATE public.schema_migrations SET checksum=$1 WHERE revision=1", checksum(migrations[0].sql)); e != nil {
		t.Fatal(e)
	}
	if _, e = p.Exec(ctx, "INSERT INTO public.schema_migrations(revision,checksum) VALUES ($1,repeat('0',64))", ExpectedRevision+1); e != nil {
		t.Fatal(e)
	}
	if e = VerifyServing(ctx, sp); e == nil {
		t.Fatal("serving accepted newer schema")
	}
	if e = Migrate(ctx, p); e == nil {
		t.Fatal("migration accepted unknown revision")
	}
	if _, e = p.Exec(ctx, "DELETE FROM public.schema_migrations WHERE revision=$1", ExpectedRevision+1); e != nil {
		t.Fatal(e)
	}
	if e = VerifySchema(ctx, p); e != nil {
		t.Fatalf("fixture must leave valid serving schema: %v", e)
	}
}
