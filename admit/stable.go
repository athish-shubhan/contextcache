package admit

import "sort"

// Append keeps loaded tools in load order and never drops one until the
// budget is full. A provider's prompt cache matches a prefix and tool
// definitions come first, so an appended tool keeps the tools before it
// cached, while evicting or sorting also loses those. It is no free lunch: the
// system prompt and the conversation come after the tools, and any change to
// the list makes them new again. When a tool does not fit, one compaction
// keeps the most used tools up to half the budget.
type Append struct {
	budget, used int
	order        []string
	cost         map[string]int
	uses         map[string]int
	Compactions  int
}

func NewAppend(budget int) *Append {
	return &Append{budget: budget, cost: map[string]int{}, uses: map[string]int{}}
}

func (c *Append) Name() string { return "append" }
func (c *Append) Used() int    { return c.used }
func (c *Append) Contains(id string) bool {
	_, ok := c.cost[id]
	return ok
}

// Items is in load order: that order is the point.
func (c *Append) Items() []string { return append([]string(nil), c.order...) }

func (c *Append) Access(id string, cost int) bool {
	c.uses[id]++
	if c.Contains(id) {
		return true
	}
	if cost > c.budget {
		return false
	}
	if c.used+cost > c.budget {
		c.compact(min(c.budget/2, c.budget-cost))
	}
	c.order = append(c.order, id)
	c.cost[id] = cost
	c.used += cost
	return false
}

// compact keeps the most used tools within room, still in load order.
// Halving the counts lets the session's interests change.
func (c *Append) compact(room int) {
	c.Compactions++
	byUse := append([]string(nil), c.order...)
	sort.SliceStable(byUse, func(i, j int) bool { return c.uses[byUse[i]] > c.uses[byUse[j]] })
	keep := map[string]bool{}
	used := 0
	for _, id := range byUse {
		if used+c.cost[id] <= room {
			keep[id] = true
			used += c.cost[id]
		}
	}
	order := c.order[:0:0]
	for _, id := range c.order {
		if keep[id] {
			order = append(order, id)
		} else {
			delete(c.cost, id)
		}
	}
	c.order, c.used = order, used
	for id, n := range c.uses {
		if n /= 2; n == 0 {
			delete(c.uses, id)
		} else {
			c.uses[id] = n
		}
	}
}
