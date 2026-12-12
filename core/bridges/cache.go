package bridges

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
)

const (
	CacheServiceName      = "BridgeCache"
	DefaultUpsertInterval = 5 * time.Second
)

// The bulk upsert is a single multi-row INSERT, so one bad row (e.g. an orphaned
// spec_id) aborts the whole batch. These metrics make that failure mode visible and
// track the self-healing fallback that drops only the offending entries.
var (
	promBridgeCacheBulkUpsertFailures = promauto.NewCounter(prometheus.CounterOpts{
		Name: "bridge_cache_bulk_upsert_failures_total",
		Help: "Total number of bridge response bulk upserts that failed and were retried entry-by-entry",
	})
	promBridgeCacheEvictions = promauto.NewCounter(prometheus.CounterOpts{
		Name: "bridge_cache_evictions_total",
		Help: "Total number of cached bridge responses evicted because their pipeline spec no longer exists",
	})
)

type Cache struct {
	// dependencies and configurations
	ORM
	interval time.Duration

	// service state
	services.Service
	eng *services.Engine

	// data state
	bridgeTypesCache     sync.Map
	bridgeLastValueCache map[string]BridgeResponse
	mu                   sync.RWMutex
}

var (
	_ ORM              = (*Cache)(nil)
	_ services.Service = (*Cache)(nil)
)

func NewCache(base ORM, lggr logger.Logger, upsertInterval time.Duration) *Cache {
	c := &Cache{
		ORM:                  base,
		interval:             upsertInterval,
		bridgeLastValueCache: make(map[string]BridgeResponse),
	}
	c.Service, c.eng = services.Config{
		Name:  CacheServiceName,
		Start: c.start,
	}.NewServiceEngine(lggr)
	return c
}

func (c *Cache) WithDataSource(ds sqlutil.DataSource) ORM {
	return NewCache(NewORM(ds), c.eng, c.interval)
}

func (c *Cache) FindBridge(ctx context.Context, name BridgeName) (BridgeType, error) {
	if bridgeType, ok := c.bridgeTypesCache.Load(name); ok {
		return bridgeType.(BridgeType), nil
	}

	ormResult, err := c.ORM.FindBridge(ctx, name)
	if err == nil {
		c.bridgeTypesCache.Store(ormResult.Name, ormResult)
	}

	return ormResult, err
}

func (c *Cache) FindBridges(ctx context.Context, names []BridgeName) ([]BridgeType, error) {
	if len(names) == 0 {
		return nil, errors.New("at least one bridge name is required")
	}

	var (
		allFoundBts []BridgeType
		searchNames []BridgeName
	)

	for _, n := range names {
		if bridgeType, ok := c.bridgeTypesCache.Load(n); ok {
			allFoundBts = append(allFoundBts, bridgeType.(BridgeType))

			continue
		}

		searchNames = append(searchNames, n)
	}

	if len(allFoundBts) == len(names) {
		return allFoundBts, nil
	}

	bts, err := c.ORM.FindBridges(ctx, searchNames)
	if err != nil {
		return nil, err
	}

	for _, bt := range bts {
		c.bridgeTypesCache.Store(bt.Name, bt)
	}

	allFoundBts = append(allFoundBts, bts...)
	if len(allFoundBts) != len(names) {
		return nil, fmt.Errorf("not all bridges exist, asked for %v, exists %v", names, allFoundBts)
	}

	return allFoundBts, nil
}

func (c *Cache) DeleteBridgeType(ctx context.Context, bt *BridgeType) error {
	err := c.ORM.DeleteBridgeType(ctx, bt)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}

	// We delete regardless of the rows affected, in case it gets out of sync
	c.bridgeTypesCache.Delete(bt.Name)

	return err
}

func (c *Cache) BridgeTypes(ctx context.Context, offset, limit int) ([]BridgeType, int, error) {
	return c.ORM.BridgeTypes(ctx, offset, limit)
}

func (c *Cache) CreateBridgeType(ctx context.Context, bt *BridgeType) error {
	err := c.ORM.CreateBridgeType(ctx, bt)
	if err != nil {
		return err
	}

	c.bridgeTypesCache.Store(bt.Name, *bt)

	return nil
}

func (c *Cache) UpdateBridgeType(ctx context.Context, bt *BridgeType, btr *BridgeTypeRequest) error {
	if err := c.ORM.UpdateBridgeType(ctx, bt, btr); err != nil {
		return err
	}

	c.bridgeTypesCache.Store(bt.Name, *bt)

	return nil
}

func (c *Cache) GetCachedResponse(ctx context.Context, dotID string, specID int32, maxElapsed time.Duration) ([]byte, error) {
	// prefer to get latest value from cache
	cached, inCache := c.latestValue(dotID, specID)
	if inCache && cached.FinishedAt.After(time.Now().Add(-maxElapsed)) {
		return cached.Value, nil
	}

	response, finishedAt, err := c.GetCachedResponseWithFinished(ctx, dotID, specID, maxElapsed)
	if err != nil {
		return nil, err
	}

	c.setValue(dotID, specID, BridgeResponse{
		DotID:      dotID,
		SpecID:     specID,
		Value:      response,
		FinishedAt: finishedAt,
	})

	return response, nil
}

func (c *Cache) UpsertBridgeResponse(ctx context.Context, dotID string, specID int32, response []byte) error {
	upsertTime := time.Now()

	// catch the rare case of a save race
	cached, inCache := c.latestValue(dotID, specID)
	if inCache && cached.FinishedAt.After(upsertTime) {
		return nil
	}

	c.setValue(dotID, specID, BridgeResponse{
		DotID:      dotID,
		SpecID:     specID,
		Value:      response,
		FinishedAt: upsertTime,
	})

	return nil
}

func (c *Cache) start(_ context.Context) error {
	ticker := services.TickerConfig{
		Initial:   c.interval,
		JitterPct: services.DefaultJitter,
	}.NewTicker(c.interval)
	c.eng.GoTick(ticker, c.doBulkUpsert)

	return nil
}

func (c *Cache) doBulkUpsert(ctx context.Context) {
	c.mu.RLock()
	values := slices.AppendSeq(make([]BridgeResponse, 0, len(c.bridgeLastValueCache)), maps.Values(c.bridgeLastValueCache))
	c.mu.RUnlock()

	if len(values) == 0 {
		return
	}

	if err := c.BulkUpsertBridgeResponse(ctx, values); err != nil {
		c.eng.Warnf("bulk upsert of bridge responses failed, retrying entry-by-entry: %s", err.Error())
		promBridgeCacheBulkUpsertFailures.Inc()
		c.upsertEntryByEntry(ctx, values)
	}
}

// upsertEntryByEntry retries each response individually so a single bad row cannot
// block the whole batch. Orphaned rows (foreign-key violations) are evicted from the
// in-memory cache; any other failure is kept and retried on the next tick.
func (c *Cache) upsertEntryByEntry(ctx context.Context, values []BridgeResponse) {
	for _, v := range values {
		// Call the embedded ORM: c.UpsertBridgeResponse only writes to the in-memory
		// cache and would persist nothing.
		if err := c.ORM.UpsertBridgeResponse(ctx, v.DotID, v.SpecID, v.Value); err != nil {
			if isForeignKeyViolation(err) {
				// Orphaned row: its pipeline spec no longer exists, so it can never be
				// persisted. Evict it so it cannot poison future batches.
				c.eng.Errorf("dropping orphaned bridge response (dot_id=%s spec_id=%d): %s", v.DotID, v.SpecID, err.Error())
				c.deleteValue(v.DotID, v.SpecID)
				promBridgeCacheEvictions.Inc()
				continue
			}
			// Transient failure (e.g. database unavailable): keep the entry and retry
			// on the next tick.
			c.eng.Warnf("bridge response upsert failed, will retry (dot_id=%s spec_id=%d): %s", v.DotID, v.SpecID, err.Error())
		}
	}
}

func (c *Cache) latestValue(dotID string, specID int32) (BridgeResponse, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cached, inCache := c.bridgeLastValueCache[responseKey(dotID, specID)]

	return cached, inCache
}

func (c *Cache) setValue(dotID string, specID int32, resp BridgeResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.bridgeLastValueCache[responseKey(dotID, specID)] = resp
}

func (c *Cache) deleteValue(dotID string, specID int32) {
	c.mu.Lock()
	defer c.mu.Unlock()

	delete(c.bridgeLastValueCache, responseKey(dotID, specID))
}

// isForeignKeyViolation reports whether err is a Postgres foreign-key violation
// (SQLSTATE 23503), matching core/services/job/orm.go.
func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
}

func responseKey(dotID string, specID int32) string {
	return fmt.Sprintf("%s||%d", dotID, specID)
}
