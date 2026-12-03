CREATE KEYSPACE IF NOT EXISTS warehouse WITH replication = {'class':'NetworkTopologyStrategy','dc1':3};
CREATE TABLE IF NOT EXISTS warehouse.inventory_by_product_zone (
    product_id text, zone_id text, available_quantity bigint, reserved_quantity bigint,
    order_reserved bigint, last_us bigint, PRIMARY KEY ((product_id), zone_id)
);
CREATE TABLE IF NOT EXISTS warehouse.inventory_by_zone (
    zone_id text, product_id text, available_quantity bigint, reserved_quantity bigint,
    PRIMARY KEY ((zone_id), product_id)
);
CREATE TABLE IF NOT EXISTS warehouse.inventory_by_product (
    product_id text PRIMARY KEY, total_available bigint, total_reserved bigint
);
CREATE TABLE IF NOT EXISTS warehouse.zones (
    zone_id text PRIMARY KEY, capacity bigint, occupied bigint
);
CREATE TABLE IF NOT EXISTS warehouse.orders (
    order_id text PRIMARY KEY, status text, items text, last_us bigint
);
CREATE TABLE IF NOT EXISTS warehouse.stream_clock (
    topic text PRIMARY KEY, epoch_us bigint
);
CREATE TABLE IF NOT EXISTS warehouse.event_plans (
    event_id uuid PRIMARY KEY, payload text, source_offset bigint
);
CREATE TABLE IF NOT EXISTS warehouse.processed_events (
    event_id uuid PRIMARY KEY, event_type text, result text, source_offset bigint,
    source_partition int, occurred_at text, schema_version int, product_id text, zone_id text, order_id text
);
INSERT INTO warehouse.zones (zone_id, capacity) VALUES ('ZONE-A', 1000000) IF NOT EXISTS;
INSERT INTO warehouse.zones (zone_id, capacity) VALUES ('ZONE-B', 1000000) IF NOT EXISTS;
INSERT INTO warehouse.zones (zone_id, capacity) VALUES ('ZONE-C', 1000000) IF NOT EXISTS;
