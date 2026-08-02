// diagnose.go
package gtids

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
)

var (
	// applyingTxnPattern matches the APPLYING_TRANSACTION column, e.g.
	// "2ac8ec13-9255-11f0-8705-6238a95b9967:42490".
	applyingTxnPattern = regexp.MustCompile(`^([0-9a-fA-F-]+):([0-9]+)$`)
	// txnInErrorPattern extracts the GTID from LAST_ERROR_MESSAGE text such as
	// "Worker 1 failed executing transaction '2ac8ec13-...-6238a95b9967:42490' at ...".
	txnInErrorPattern = regexp.MustCompile(`transaction '([0-9a-fA-F-]+):([0-9]+)'`)
	// logPosPattern extracts the source binlog file from the same error text
	// ("at source log binlog.000060, end_log_pos ..." / MariaDB says "master log").
	logPosPattern = regexp.MustCompile(`at (?:source|master) log (\S+), end_log_pos`)
)

// stuckTransaction describes the exact GTID a replica's SQL thread stopped on.
type stuckTransaction struct {
	UUID       string
	Txn        int
	Errno      string
	ErrorMsg   string
	BinlogFile string
}

// findStuckTransaction looks up performance_schema.replication_applier_status_by_worker
// for the first worker reporting an error and extracts the exact GTID and source
// binlog file it choked on. Best-effort: returns (nil, nil) if the table doesn't
// exist (e.g. MariaDB), the server can't be queried for it, or no worker is
// currently erroring — callers should fall back to the raw Last_SQL_Error text.
func findStuckTransaction(ctx context.Context, db *sql.DB) (*stuckTransaction, error) {
	var errno, errMsg, applyingTxn string
	err := db.QueryRowContext(ctx, `
		SELECT LAST_ERROR_NUMBER, LAST_ERROR_MESSAGE, APPLYING_TRANSACTION
		FROM performance_schema.replication_applier_status_by_worker
		WHERE LAST_ERROR_NUMBER <> 0
		ORDER BY WORKER_ID LIMIT 1`).Scan(&errno, &errMsg, &applyingTxn)
	if err != nil {
		// No erroring worker found, or the table doesn't exist on this server
		// (e.g. MariaDB) — degrade gracefully rather than failing the diagnosis.
		return nil, nil
	}

	uuid, txn := "", 0
	if m := applyingTxnPattern.FindStringSubmatch(applyingTxn); m != nil {
		uuid = m[1]
		txn, _ = strconv.Atoi(m[2])
	} else if m := txnInErrorPattern.FindStringSubmatch(errMsg); m != nil {
		uuid = m[1]
		txn, _ = strconv.Atoi(m[2])
	}
	if uuid == "" {
		return nil, nil
	}

	binlogFile := ""
	if m := logPosPattern.FindStringSubmatch(errMsg); m != nil {
		binlogFile = m[1]
	}

	return &stuckTransaction{UUID: uuid, Txn: txn, Errno: errno, ErrorMsg: errMsg, BinlogFile: binlogFile}, nil
}

// DiagnoseStuckReplication checks whether the replica's replication threads are
// running. If not, it pinpoints the exact GTID the SQL thread is stuck on,
// computes how many outstanding source transactions are blocking it (accounting
// for gaps in the source's GTID ranges), and prints ready-to-run commands to
// inspect what those transactions actually do.
func DiagnoseStuckReplication(ctx context.Context, db1, db2 *sql.DB, source, sourcePort, target, targetPort string) error {
	_, sourceGtidSet, err := getServerInfo(ctx, db1)
	if err != nil {
		return fmt.Errorf("failed to get source server info: %w", err)
	}

	_, _, statusCmd, err := determineReplicationCommands(ctx, db2)
	if err != nil {
		return fmt.Errorf("failed to determine replication commands: %w", err)
	}

	rows, err := db2.QueryContext(ctx, statusCmd)
	if err != nil {
		return fmt.Errorf("failed to query replication status: %w", err)
	}
	defer rows.Close()

	columns := map[string]string{}
	if rows.Next() {
		if columns, err = scanRowAsMap(rows); err != nil {
			return err
		}
	}
	pick := func(names ...string) string {
		for _, name := range names {
			if v, ok := columns[name]; ok {
				return v
			}
		}
		return ""
	}
	ioRunning := pick("Slave_IO_Running", "Replica_IO_Running")
	sqlRunning := pick("Slave_SQL_Running", "Replica_SQL_Running")

	fmt.Println("\nDiagnosis:")
	if ioRunning == "Yes" && sqlRunning == "Yes" {
		fmt.Printf("%s Replication is running normally on %s - nothing to diagnose.\n", green("[+]"), target)
		return nil
	}
	fmt.Printf("%s Replication is not running on %s (IO=%s SQL=%s)\n", red("[-]"), target, ioRunning, sqlRunning)

	stuck, err := findStuckTransaction(ctx, db2)
	if err != nil {
		return fmt.Errorf("failed to inspect replication_applier_status_by_worker: %w", err)
	}
	if stuck == nil {
		fmt.Println(yellow("[i]"), "Could not automatically identify the stuck GTID. Check Last_SQL_Error/Last_IO_Error above, or run:")
		fmt.Printf("    mysql -h %s -P %s -e \"SELECT * FROM performance_schema.replication_applier_status_by_worker\\G\"\n", target, targetPort)
		return nil
	}

	fmt.Printf("%s Stuck at transaction: %s:%d (errno %s)\n", yellow("[i]"), stuck.UUID, stuck.Txn, stuck.Errno)

	rangeEnd := stuck.Txn
	if sourceSet, parseErr := NewOracleGtidSet(sourceGtidSet); parseErr == nil {
		for _, entry := range sourceSet.GtidEntries {
			if entry.UUID != stuck.UUID {
				continue
			}
			if _, end, found := entry.IntervalContaining(stuck.Txn); found {
				rangeEnd = end
				outstanding := end - stuck.Txn + 1
				fmt.Printf("%s Source has %s through :%d -> %d outstanding transaction(s) blocking replication.\n",
					blue("[i]"), stuck.UUID, end, outstanding)
			}
			break
		}
	}

	fmt.Println("\nSuggested commands to see exactly what's blocking:")
	fmt.Printf("    mysql -h %s -P %s -e \"SELECT * FROM performance_schema.replication_applier_status_by_worker\\G\"\n", target, targetPort)
	if stuck.BinlogFile == "" {
		fmt.Println(yellow("[i]"), "Could not determine the source binlog file from the error message - check Last_SQL_Error above for it.")
		return nil
	}
	fmt.Printf("    mysqlbinlog -h %s -P %s -r --include-gtids='%s:%d-%d' %s | grep -iE \"^(CREATE|DROP|ALTER|USE)\"\n",
		source, sourcePort, stuck.UUID, stuck.Txn, rangeEnd, stuck.BinlogFile)

	return nil
}
