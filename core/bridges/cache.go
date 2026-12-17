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

	"golang.org/x/sync/singleflight"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
)

const (
	CacheServiceName      = "BridgeCache"
	DefaultUpsertInterval = 5 * time.Second
)

// readErrorBackoff is the wait before the database is read again for a key
// after consecutive failed reads: the first entry after one failure, the
// second after two, and the last for every failure past the end.
var readErrorBackoff = []time.Duration{
	1 * time.Second,
	3 * time.Second,
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

// lastValueMiss is the outcome of the failed database reads for a key that has
// no value in memory.
type lastValueMiss struct {
	// noRow is set once a read found no row within the TTL.
	noRow bool
	// failures counts consecutive reads that failed for any other reason, and
	// retryAt is when the next read may run.
	failures int
	retryAt  time.Time
}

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
	// bridgeLastValueMisses holds the failed database reads for response keys
	// not in bridgeLastValueCache.
	bridgeLastValueMisses map[string]lastValueMiss
	mu                    sync.RWMutex
	// lastValueLoads lets one database read run per response key at a time.
	lastValueLoads singleflight.Group
	// now is time.Now, replaced in tests.
	now func() time.Time
}

var (
	_ ORM              = (*Cache)(nil)
	_ services.Service = (*Cache)(nil)
)

func NewCache(base ORM, lggr logger.Logger, upsertInterval time.Duration) *Cache {
	c := &Cache{
		ORM:                   base,
		interval:              upsertInterval,
		bridgeLastValueCache:  make(map[string]BridgeResponse),
		bridgeLastValueMisses: make(map[string]lastValueMiss),
		now:                   time.Now,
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

// GetCachedResponse returns the last good response of a task if it finished
// within maxElapsed. Bridge tasks call it on every failed request, so it reads
// the database only for a key it does not hold in memory, and at most one read
// per key at a time.
//
// Only this cache writes bridge_last_value, from memory, so the database never
// holds a newer value for a key that is in memory, and never gains a row for a
// key that is not. A read that finds no row is therefore not repeated until a
// value is stored. A read that fails is repeated after readErrorBackoff.
func (c *Cache) GetCachedResponse(ctx context.Context, dotID string, specID int32, maxElapsed time.Duration) ([]byte, error) {
	key := responseKey(dotID, specID)
	cached, inCache, miss := c.lastValueOrMiss(key)
	if inCache {
		if cached.FinishedAt.After(c.now().Add(-maxElapsed)) {
			return cached.Value, nil
		}
		return nil, errNoCachedResponse(dotID, specID)
	}
	if miss.noRow || c.now().Before(miss.retryAt) {
		return nil, errNoCachedResponse(dotID, specID)
	}

	response, err, _ := c.lastValueLoads.Do(key, func() (any, error) {
		response, finishedAt, err := c.GetCachedResponseWithFinished(ctx, dotID, specID, maxElapsed)
		switch {
		case errors.Is(err, context.Canceled):
			// The caller gave up, which says nothing about the database.
			return nil, err
		case err != nil:
			c.recordMiss(key, errors.Is(err, sql.ErrNoRows))
			return nil, err
		}
		c.setValue(dotID, specID, BridgeResponse{
			DotID:      dotID,
			SpecID:     specID,
			Value:      response,
			FinishedAt: finishedAt,
		})
		return response, nil
	})
	if err != nil {
		return nil, err
	}
	return response.([]byte), nil
}

// errNoCachedResponse wraps sql.ErrNoRows, which callers treat as a plain
// cache miss.
func errNoCachedResponse(dotID string, specID int32) error {
	return fmt.Errorf("no last good value for task %s spec %d: %w", dotID, specID, sql.ErrNoRows)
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
		c.eng.Warnf("bulk upsert of bridge responses failed: %s", err.Error())
	}
}

func (c *Cache) latestValue(dotID string, specID int32) (BridgeResponse, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cached, inCache := c.bridgeLastValueCache[responseKey(dotID, specID)]

	return cached, inCache
}

// lastValueOrMiss returns the value held for key, or when there is none, the
// outcome of the failed database reads for it.
func (c *Cache) lastValueOrMiss(key string) (BridgeResponse, bool, lastValueMiss) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	cached, inCache := c.bridgeLastValueCache[key]

	return cached, inCache, c.bridgeLastValueMisses[key]
}

func (c *Cache) setValue(dotID string, specID int32, resp BridgeResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()

	key := responseKey(dotID, specID)
	c.bridgeLastValueCache[key] = resp
	delete(c.bridgeLastValueMisses, key)
}

// recordMiss records a failed database read for key. A missing row holds until
// a value is stored. Any other failure delays the next read per
// readErrorBackoff.
func (c *Cache) recordMiss(key string, noRow bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	miss := c.bridgeLastValueMisses[key]
	if noRow {
		miss.noRow = true
	} else {
		miss.failures++
		miss.retryAt = c.now().Add(readErrorBackoff[min(miss.failures, len(readErrorBackoff))-1])
	}
	c.bridgeLastValueMisses[key] = miss
}

func responseKey(dotID string, specID int32) string {
	return fmt.Sprintf("%s||%d", dotID, specID)
}
