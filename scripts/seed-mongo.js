// Seeds the local MongoDB with a small shop, once: the image runs this on
// its first start. Development only.
const shop = db.getSiblingDB("rida");
shop.createUser({ user: "rida", pwd: "rida", roles: [{ role: "readWrite", db: "rida" }, { role: "clusterMonitor", db: "admin" }] });

const countries = ["EE", "FI", "SE", "LV", "DE"];
const customers = [];
for (let i = 1; i <= 200; i++) {
  customers.push({
    _id: i,
    name: `Customer ${i}`,
    email: `customer${i}@example.com`,
    country: countries[i % countries.length],
    joined: new Date(Date.UTC(2025, i % 12, 1 + (i % 28))),
    vip: i % 17 === 0,
    address: { city: ["Tallinn", "Tartu", "Helsinki", "Riga", "Berlin"][i % 5], zip: String(10000 + i) },
  });
}
shop.customers.insertMany(customers);

const statuses = ["pending", "paid", "shipped", "cancelled"];
const products = ["Wolf mug", "Bog boots", "Sauna hat", "Rye bread", "Wool socks"];
const orders = [];
for (let i = 1; i <= 10000; i++) {
  const items = [];
  for (let k = 0; k <= i % 3; k++) {
    items.push({ product: products[(i + k) % products.length], qty: 1 + ((i + k) % 4), price: NumberDecimal(String(5 + ((i * 7 + k) % 40) + 0.5)) });
  }
  orders.push({
    _id: ObjectId(i.toString(16).padStart(24, "0")),
    number: i,
    customer_id: 1 + (i % 200),
    status: statuses[i % statuses.length],
    total: NumberDecimal(String(10 + ((i * 37) % 500) + 0.99)),
    at: new Date(Date.UTC(2026, 0, 1) + i * 3600 * 1000),
    items: items,
    ...(i % 10 === 0 ? { note: "gift wrap" } : {}),
  });
}
shop.orders.insertMany(orders);
shop.orders.createIndex({ customer_id: 1, at: -1 });
shop.orders.createIndex({ status: 1 }, { partialFilterExpression: { status: { $in: ["pending", "paid"] } } });
shop.customers.createIndex({ email: 1 }, { unique: true });
shop.createCollection("paid_orders", { viewOn: "orders", pipeline: [{ $match: { status: "paid" } }] });
shop.runCommand({
  collMod: "customers",
  validator: { $jsonSchema: { bsonType: "object", required: ["name", "email"], properties: { country: { enum: countries } } } },
});
print("seeded");
