package bridges

import "context"

// TestingBulkUpsert runs a single flush cycle synchronously, so tests do not have to
// wait for the cache's ticker.
func (c *Cache) TestingBulkUpsert(ctx context.Context) {
	c.doBulkUpsert(ctx)
}

// TestingHasValue reports whether the in-memory cache holds a response for the key.
func (c *Cache) TestingHasValue(dotID string, specID int32) bool {
	_, ok := c.latestValue(dotID, specID)
	return ok
}
