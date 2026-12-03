package stock

import "context"

func Apply(ctx context.Context, db Store, e Event, version, partition int, offset int64) (string, error) {
	if !validID(e.ID) {
		return "", invalid("event_id должен быть UUID")
	}
	done, err := db.Done(ctx, e.ID)
	if err != nil {
		return "", err
	}
	if done != nil && *done != offset {
		return "duplicate", nil
	}
	plan, err := db.Pending(ctx, e.ID)
	if err != nil {
		return "", err
	}
	if plan == nil {
		audit := Audit{Type: e.Type, Time: e.Time, Product: e.Product, Zone: e.Zone, OrderID: e.OrderID,
			Supplier: e.Supplier, Version: version, Partition: partition, Offset: offset}
		plan, err = MakePlan(ctx, db, e, audit)
		if err != nil {
			return "", err
		}
		plan, err = db.Claim(ctx, e.ID, plan)
		if err != nil {
			return "", err
		}
	}
	// Даже если строка аудита уже видна, исходный offset повторяет весь batch.
	if err := db.Project(ctx, e.ID, plan); err != nil {
		return "", err
	}
	if done != nil {
		return "duplicate", nil
	}
	return plan.Audit.Result, nil
}
