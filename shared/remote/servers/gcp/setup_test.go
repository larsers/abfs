// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gcp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	re "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/abfs/shared/entities"
	"github.com/google/abfs/shared/objects"
	"github.com/google/abfs/shared/reapi"
	"github.com/google/abfs/shared/remote"
	"github.com/google/abfs/shared/remote/servers/gcp/casdb"
)

func setupOpts(t *testing.T, dbID string) *SetupOpts {
	dropDatabaseAtCleanup(t, dbID)
	return &SetupOpts{
		ProjectID:  emulatorProject,
		InstanceID: emulatorInstance,
		DatabaseID: dbID,
		BtInstance: emulatorBigtable,
		BucketName: newEmulatorBucket(t),
	}
}

func TestSetup_CreatesMissingResourcesAndCanRunAgain(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	newEmulatorDatabase(t) // creates the emulator instance
	newEmptyEmulatorBigtable(t)
	opts := setupOpts(t, randomID(t, "t"))

	require.NoError(Setup(ctx, opts))
	require.NoError(Setup(ctx, opts))

	adm, err := bigtable.NewAdminClient(ctx, emulatorProject, emulatorBigtable)
	require.NoError(err)
	defer adm.Close()
	for _, table := range serverTables(false) {
		info, err := adm.TableInfo(ctx, table.name)
		require.NoError(err)
		require.ElementsMatch(table.families, info.Families, table.name)
		for _, f := range info.FamilyInfos {
			require.Equal(bigtable.MaxVersionsPolicy(1), f.FullGCPolicy, "%s:%s", table.name, f.Name)
		}
	}

	s, err := New(ctx, &NewServerOpts{
		ProjectID: opts.ProjectID, InstanceID: opts.InstanceID, DatabaseID: opts.DatabaseID,
		BtInstance: opts.BtInstance, BucketName: opts.BucketName, MaxCachedHeaders: 1024, MaxCachedContents: 1024,
	})
	require.NoError(err)
	defer s.Close()
	require.NoError(s.PutRefs(ctx, "example.com", "p", []remote.RefHash{{Ref: "refs/heads/main", Hash: entities.EmptyDirHash}}))
}

// familyPolicies returns the GC policy of every column family in Bigtable, by
// "table:family".
func familyPolicies(t *testing.T, adm *bigtable.AdminClient) map[string]bigtable.GCPolicy {
	t.Helper()
	ctx := context.Background()
	tables, err := adm.Tables(ctx)
	require.NoError(t, err)
	policies := map[string]bigtable.GCPolicy{}
	for _, table := range tables {
		info, err := adm.TableInfo(ctx, table)
		require.NoError(t, err)
		for _, f := range info.FamilyInfos {
			policies[table+":"+f.Name] = f.FullGCPolicy
		}
	}
	return policies
}

func TestSetupBigtable_InterruptedRunLeavesNoFamilyWithoutPolicy(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	var requests atomic.Int32
	newEmptyEmulatorBigtable(t, grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if strings.HasSuffix(info.FullMethod, "/ModifyColumnFamilies") && requests.Add(1) == 2 {
			return nil, status.Error(codes.PermissionDenied, "interrupted")
		}
		return handler(ctx, req)
	}))
	adm, err := bigtable.NewAdminClient(ctx, emulatorProject, emulatorBigtable)
	require.NoError(err)
	defer adm.Close()

	require.ErrorContains(setupBigtable(ctx, emulatorProject, emulatorBigtable, false), "interrupted")
	require.Equal(map[string]bigtable.GCPolicy{"objects:meta": bigtable.MaxVersionsPolicy(1)}, familyPolicies(t, adm))

	require.NoError(setupBigtable(ctx, emulatorProject, emulatorBigtable, false))
	want := map[string]bigtable.GCPolicy{}
	for _, table := range serverTables(false) {
		for _, family := range table.families {
			want[table.name+":"+family] = bigtable.MaxVersionsPolicy(1)
		}
	}
	require.Equal(want, familyPolicies(t, adm))
}

func TestSetupBigtable_SetsOnlyMissingPolicies(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	newEmulatorBigtable(t) // creates the families without a policy
	adm, err := bigtable.NewAdminClient(ctx, emulatorProject, emulatorBigtable)
	require.NoError(err)
	defer adm.Close()
	require.NoError(adm.SetGCPolicy(ctx, "objects", "data", bigtable.MaxVersionsPolicy(3)))
	require.NoError(adm.SetGCPolicy(ctx, "maps", "cf", bigtable.MaxAgePolicy(time.Hour)))

	require.NoError(setupBigtable(ctx, emulatorProject, emulatorBigtable, false))

	policies := familyPolicies(t, adm)
	require.Equal(bigtable.MaxVersionsPolicy(1), policies["objects:meta"])
	require.Equal(bigtable.MaxVersionsPolicy(3), policies["objects:data"])
	require.Equal(bigtable.MaxAgePolicy(time.Hour), policies["maps:cf"])
	require.Equal(bigtable.MaxVersionsPolicy(1), policies["chunks:data"])
}

// The schema shipped before had a foreign key from Refs.Target to an Objects
// table the server never writes.
var schemaWithRefsTargetForeignKey = []string{
	"CREATE TABLE Objects (ObjectId STRING(128), AddTime TIMESTAMP NOT NULL, Type STRING(64) NOT NULL, Size INT64 NOT NULL, ContentEncoding STRING(64) NOT NULL, Content STRING(MAX) NOT NULL) PRIMARY KEY (ObjectId)",
	`CREATE SEQUENCE ProjectIdSequence OPTIONS (sequence_kind="bit_reversed_positive")`,
	"CREATE TABLE Projects (ProjectId INT64 DEFAULT (GET_NEXT_SEQUENCE_VALUE(SEQUENCE ProjectIdSequence)), Host STRING(MAX) NOT NULL, Project STRING(MAX) NOT NULL) PRIMARY KEY (ProjectId)",
	"CREATE UNIQUE INDEX ProjectsIndex ON Projects(Host, Project)",
	"CREATE TABLE Refs (ProjectId INT64 NOT NULL, Ref STRING(MAX) NOT NULL, UpdateTime TIMESTAMP NOT NULL, Target STRING(128), CONSTRAINT FK_Refs_ProjectId FOREIGN KEY (ProjectId) REFERENCES Projects (ProjectId), CONSTRAINT FK_Refs_TargetId FOREIGN KEY (Target) REFERENCES Objects (ObjectId)) PRIMARY KEY (ProjectId, Ref)",
	"CREATE INDEX RefsRefIndex ON Refs(Ref)",
}

func TestSetup_DropsRefsTargetForeignKeyAndKeepsData(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	newEmulatorDatabase(t)
	newEmulatorBigtable(t)
	opts := setupOpts(t, randomID(t, "t"))
	spannerDB := fmt.Sprintf("projects/%s/instances/%s/databases/%s", opts.ProjectID, opts.InstanceID, opts.DatabaseID)

	dc, err := database.NewDatabaseAdminClient(ctx)
	require.NoError(err)
	defer dc.Close()
	op, err := dc.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          fmt.Sprintf("projects/%s/instances/%s", opts.ProjectID, opts.InstanceID),
		CreateStatement: "CREATE DATABASE `" + opts.DatabaseID + "`",
		ExtraStatements: schemaWithRefsTargetForeignKey,
	})
	require.NoError(err)
	_, err = op.Wait(ctx)
	require.NoError(err)
	client, err := spanner.NewClient(ctx, spannerDB)
	require.NoError(err)
	defer client.Close()
	_, err = client.Apply(ctx, []*spanner.Mutation{spanner.Insert("Projects", []string{"Host", "Project"}, []any{"example.com", "kept"})})
	require.NoError(err)

	require.NoError(Setup(ctx, opts))

	s, err := New(ctx, &NewServerOpts{
		ProjectID: opts.ProjectID, InstanceID: opts.InstanceID, DatabaseID: opts.DatabaseID,
		BtInstance: opts.BtInstance, BucketName: opts.BucketName, MaxCachedHeaders: 1024, MaxCachedContents: 1024,
	})
	require.NoError(err)
	defer s.Close()
	require.NoError(s.PutRefs(ctx, "example.com", "kept", []remote.RefHash{{Ref: "refs/heads/main", Hash: entities.EmptyDirHash}}))
	refs, err := s.SearchRefs(ctx, "example.com", "", "", 0)
	require.NoError(err)
	require.Equal([]remote.ProjectRefHash{{Project: "kept", Ref: "refs/heads/main", Hash: entities.EmptyDirHash}}, refs)
}

func TestSetup_AddsGCResourcesToExistingDeployment(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	newEmulatorDatabase(t)
	newEmptyEmulatorBigtable(t)
	opts := setupOpts(t, randomID(t, "t"))

	// The resources as plain init creates them.
	require.NoError(Setup(ctx, opts))
	btClient, err := bigtable.NewClient(ctx, emulatorProject, emulatorBigtable)
	require.NoError(err)
	defer btClient.Close()
	mut := bigtable.NewMutation()
	mut.Set("meta", "type", bigtable.Now(), []byte("blob"))
	require.NoError(btClient.Open("objects").Apply(ctx, "kept", mut))
	adm, err := bigtable.NewAdminClient(ctx, emulatorProject, emulatorBigtable)
	require.NoError(err)
	defer adm.Close()
	tables, err := adm.Tables(ctx)
	require.NoError(err)
	require.NotContains(tables, "abfsgc")
	info, err := adm.TableInfo(ctx, "objects")
	require.NoError(err)
	require.ElementsMatch([]string{"meta", "data"}, info.Families)
	client, err := spanner.NewClient(ctx, fmt.Sprintf("projects/%s/instances/%s/databases/%s", opts.ProjectID, opts.InstanceID, opts.DatabaseID))
	require.NoError(err)
	defer client.Close()
	for _, table := range []string{"AbfsGcState", "AbfsGcServers", "AbfsGcLists"} {
		err := client.Single().Query(ctx, spanner.Statement{SQL: "SELECT 1 FROM " + table}).Do(func(*spanner.Row) error { return nil })
		require.Error(err, table)
	}

	opts.GC = true
	require.NoError(Setup(ctx, opts))
	require.NoError(Setup(ctx, opts))

	for _, table := range serverTables(true) {
		info, err := adm.TableInfo(ctx, table.name)
		require.NoError(err)
		require.ElementsMatch(table.families, info.Families, table.name)
		for _, f := range info.FamilyInfos {
			require.Equal(bigtable.MaxVersionsPolicy(1), f.FullGCPolicy, "%s:%s", table.name, f.Name)
		}
	}
	row, err := btClient.Open("objects").ReadRow(ctx, "kept")
	require.NoError(err)
	require.NotEmpty(row)
	for _, table := range []string{"AbfsGcState", "AbfsGcServers", "AbfsGcLists"} {
		err := client.Single().Query(ctx, spanner.Statement{SQL: "SELECT 1 FROM " + table}).Do(func(*spanner.Row) error { return nil })
		require.NoError(err, table)
	}
	s, err := New(ctx, &NewServerOpts{
		ProjectID: opts.ProjectID, InstanceID: opts.InstanceID, DatabaseID: opts.DatabaseID,
		BtInstance: opts.BtInstance, BucketName: opts.BucketName, MaxCachedHeaders: 1024, MaxCachedContents: 1024, GC: true, CacheTTL: time.Hour, GCTouchInterval: time.Hour, GCHeartbeatInterval: time.Minute,
	})
	require.NoError(err)
	require.NoError(s.Close())
}

// Only a server with the Remote Execution API cache needs the tables of its
// indexes, which init adds to a database of an earlier version.
func TestNew_REAPITables(t *testing.T) {
	require := require.New(t)
	ctx := context.Background()
	newEmulatorBigtableWith(t, bigtableTables)
	o := setupOpts(t, newEmulatorDatabase(t))
	opts := &NewServerOpts{
		ProjectID: o.ProjectID, InstanceID: o.InstanceID, DatabaseID: o.DatabaseID,
		BtInstance: o.BtInstance, BucketName: o.BucketName, MaxCachedHeaders: 1024, MaxCachedContents: 1024,
	}
	s, err := New(ctx, opts)
	require.NoError(err)
	require.NoError(s.Close())

	opts.REAPI = true
	adm, err := bigtable.NewAdminClient(ctx, emulatorProject, emulatorBigtable)
	require.NoError(err)
	defer adm.Close()
	for _, table := range reapiTables {
		_, err = New(ctx, opts)
		require.ErrorContains(err, "Bigtable table "+table.name)
		require.ErrorContains(err, "abfs server gcp init")
		require.NoError(adm.CreateTable(ctx, table.name))
	}

	require.NoError(Setup(ctx, o))
	hash := entities.SHA256(sha256.Sum256([]byte("content")))
	want := []reapi.IndexedBlob{{Hash: objects.HashBlobBytes([]byte("content")), Size: 7}}
	chunk := &re.Digest{Hash: "chunk", SizeBytes: 7}
	const function = re.DigestFunction_SHA256
	for i := range 2 {
		s, err = New(ctx, opts)
		require.NoError(err)
		index := NewFilterServer(s, nil)
		if i == 0 {
			require.NoError(index.StoreSHA256(ctx, hash, want[0]))
			require.NoError(index.StoreChunks(ctx, function, "blob", []*re.Digest{chunk}))
		}
		got, err := index.LookupSHA256(ctx, []entities.SHA256{hash})
		require.NoError(err)
		require.Equal(want, got)
		chunks, err := index.LookupChunks(ctx, function, "blob")
		require.NoError(err)
		require.Len(chunks, 1)
		require.True(proto.Equal(chunk, chunks[0]), "%v", chunks[0])

		refusing := NewFilterServer(s, regexp.MustCompile(""))
		_, err = refusing.LookupChunks(ctx, function, "blob")
		require.ErrorContains(err, "cannot serve")
		require.ErrorContains(refusing.StoreChunks(ctx, function, "blob", nil), "cannot serve")
		require.NoError(s.Close())
		require.NoError(Setup(ctx, o))
	}
}

func TestSetup_MissingBucket(t *testing.T) {
	newEmulatorDatabase(t)
	newEmulatorBigtable(t)
	opts := setupOpts(t, randomID(t, "t"))
	opts.BucketName = "no-such-bucket"
	require.ErrorContains(t, Setup(context.Background(), opts), "no-such-bucket")
}

func TestNew_ChecksResources(t *testing.T) {
	ctx := context.Background()
	newOpts := func(o *SetupOpts) *NewServerOpts {
		return &NewServerOpts{
			ProjectID: o.ProjectID, InstanceID: o.InstanceID, DatabaseID: o.DatabaseID,
			BtInstance: o.BtInstance, BucketName: o.BucketName, MaxCachedHeaders: 1024, MaxCachedContents: 1024, GC: o.GC, CacheTTL: time.Hour, GCTouchInterval: time.Hour, GCHeartbeatInterval: time.Minute,
		}
	}
	tests := []struct {
		name    string
		prepare func(t *testing.T) *SetupOpts
		wantErr string
	}{
		{
			name: "GC without GC Spanner tables",
			prepare: func(t *testing.T) *SetupOpts {
				newEmulatorBigtable(t)
				o := setupOpts(t, newEmulatorDatabaseWith(t, casdb.SchemaStatements()))
				o.GC = true
				return o
			},
			wantErr: "init --gc",
		},
		{
			name: "GC without table abfsgc",
			prepare: func(t *testing.T) *SetupOpts {
				newEmulatorBigtableWith(t, serverTables(false))
				o := setupOpts(t, newEmulatorDatabase(t))
				o.GC = true
				return o
			},
			wantErr: "Bigtable table abfsgc",
		},
		{
			name: "GC without family abfsgc",
			prepare: func(t *testing.T) *SetupOpts {
				tables := serverTables(true)
				tables[0].families = []string{"meta", "data"}
				newEmulatorBigtableWith(t, tables)
				o := setupOpts(t, newEmulatorDatabase(t))
				o.GC = true
				return o
			},
			wantErr: "column family abfsgc",
		},
		{
			name: "missing bucket",
			prepare: func(t *testing.T) *SetupOpts {
				newEmulatorBigtable(t)
				o := setupOpts(t, newEmulatorDatabase(t))
				o.BucketName = "no-such-bucket"
				return o
			},
			wantErr: "no-such-bucket",
		},
		{
			name: "missing Bigtable table",
			prepare: func(t *testing.T) *SetupOpts {
				newEmptyEmulatorBigtable(t)
				return setupOpts(t, newEmulatorDatabase(t))
			},
			wantErr: "Bigtable table objects",
		},
		{
			name: "missing Spanner table",
			prepare: func(t *testing.T) *SetupOpts {
				newEmulatorBigtable(t)
				newEmulatorDatabase(t)
				o := setupOpts(t, randomID(t, "t"))
				createDatabase(t, o, []string{"CREATE TABLE Other (Id INT64) PRIMARY KEY (Id)"})
				return o
			},
			wantErr: "Projects",
		},
		{
			name: "refs target foreign key",
			prepare: func(t *testing.T) *SetupOpts {
				newEmulatorBigtable(t)
				newEmulatorDatabase(t)
				o := setupOpts(t, randomID(t, "t"))
				createDatabase(t, o, schemaWithRefsTargetForeignKey)
				return o
			},
			wantErr: "FK_Refs_TargetId",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := tt.prepare(t)
			s, err := New(ctx, newOpts(o))
			if err == nil {
				_ = s.Close()
			}
			require.ErrorContains(t, err, tt.wantErr)
			require.ErrorContains(t, err, "abfs server gcp init")
		})
	}
}

// A server with --gc stops at start on an app profile that refuses the
// conditional writes of a rescue, and the error names the fix. A transient
// error is retried, and another error stops the server without blaming the
// profile. A read-only server, as the collector's commands use, rescues
// nothing and starts.
func TestNew_ChecksSingleRowTransactions(t *testing.T) {
	const refusal = "single-row transactions are not allowed by this app profile"
	const profileFix = "gcloud bigtable app-profiles update default --instance=test-bt --route-to=<cluster> --transactional-writes"
	tests := []struct {
		name string
		// fail is the code of the first failed probes, failures their number,
		// 0 for all.
		fail     codes.Code
		failures int32
		readOnly bool
		wantErr  []string
		notErr   string
	}{
		{name: "profile refuses conditional writes", fail: codes.FailedPrecondition, wantErr: []string{profileFix, refusal}},
		{name: "read-only on a profile that refuses them", fail: codes.FailedPrecondition, readOnly: true},
		{name: "one transient error", fail: codes.Unavailable, failures: 1},
		{name: "other error", fail: codes.PermissionDenied, wantErr: []string{"failed to check that a conditional write to Bigtable table objects works", refusal}, notErr: "app-profiles"},
		{name: "emulator default profile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			fail := grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
				if strings.HasSuffix(info.FullMethod, "/CheckAndMutateRow") {
					if n := calls.Add(1); tt.fail != codes.OK && (tt.failures == 0 || n <= tt.failures) {
						return nil, status.Error(tt.fail, refusal)
					}
				}
				return handler(ctx, req)
			})
			newEmulatorBigtableWith(t, serverTables(true), fail)
			o := setupOpts(t, newEmulatorDatabase(t))
			s, err := New(context.Background(), &NewServerOpts{
				ProjectID: o.ProjectID, InstanceID: o.InstanceID, DatabaseID: o.DatabaseID, BtInstance: o.BtInstance, BucketName: o.BucketName,
				MaxCachedHeaders: 1024, MaxCachedContents: 1024, GC: true, GCReadOnly: tt.readOnly, CacheTTL: time.Hour, GCTouchInterval: time.Hour, GCHeartbeatInterval: time.Minute,
			})
			if err == nil {
				_ = s.Close()
			}
			if tt.wantErr == nil {
				require.NoError(t, err)
				if tt.failures > 0 {
					require.Equal(t, tt.failures+1, calls.Load())
				}
				return
			}
			for _, w := range tt.wantErr {
				require.ErrorContains(t, err, w)
			}
			if tt.notErr != "" {
				require.NotContains(t, err.Error(), tt.notErr)
			}
		})
	}
}

// A read-only server, as the collector's commands use, writes nothing to
// Bigtable at start, with the small pools of a command; a server with --gc
// probes with writes.
func TestNew_ReadOnlyGCWritesNothingToBigtable(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		var writes atomic.Int32
		count := func(method string) {
			switch method[strings.LastIndexByte(method, '/')+1:] {
			case "MutateRow", "MutateRows", "CheckAndMutateRow", "ReadModifyWriteRow":
				writes.Add(1)
			}
		}
		unary := grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			count(info.FullMethod)
			return handler(ctx, req)
		})
		stream := grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			count(info.FullMethod)
			return handler(srv, ss)
		})
		newEmulatorBigtableWith(t, serverTables(true), unary, stream)
		o := setupOpts(t, newEmulatorDatabase(t))
		s, err := New(context.Background(), &NewServerOpts{
			ProjectID: o.ProjectID, InstanceID: o.InstanceID, DatabaseID: o.DatabaseID, BtInstance: o.BtInstance, BucketName: o.BucketName,
			MaxCachedHeaders: 1024, MaxCachedContents: 1024, SmallPools: readOnly, GC: true, GCReadOnly: readOnly, CacheTTL: time.Hour, GCTouchInterval: time.Hour, GCHeartbeatInterval: time.Minute,
		})
		require.NoError(t, err)
		require.NoError(t, s.Close())
		require.Equal(t, readOnly, writes.Load() == 0, writes.Load())
	}
}

func createDatabase(t *testing.T, o *SetupOpts, ddl []string) {
	t.Helper()
	ctx := context.Background()
	dc, err := database.NewDatabaseAdminClient(ctx)
	require.NoError(t, err)
	defer dc.Close()
	op, err := dc.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          fmt.Sprintf("projects/%s/instances/%s", o.ProjectID, o.InstanceID),
		CreateStatement: "CREATE DATABASE `" + o.DatabaseID + "`",
		ExtraStatements: ddl,
	})
	require.NoError(t, err)
	_, err = op.Wait(ctx)
	require.NoError(t, err)
}

func TestClose_ClosesStorageClient(t *testing.T) {
	ctx := context.Background()
	newEmulatorBigtable(t)
	o := setupOpts(t, newEmulatorDatabase(t))
	s, err := New(ctx, &NewServerOpts{
		ProjectID: o.ProjectID, InstanceID: o.InstanceID, DatabaseID: o.DatabaseID,
		BtInstance: o.BtInstance, BucketName: o.BucketName, MaxCachedHeaders: 1024, MaxCachedContents: 1024,
	})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	// An open client lists the empty bucket and returns iterator.Done.
	_, err = s.storage.Bucket(o.BucketName).Objects(ctx, nil).Next()
	require.Error(t, err)
	require.NotErrorIs(t, err, iterator.Done)
}
