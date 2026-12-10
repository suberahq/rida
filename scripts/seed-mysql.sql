-- A small shop for trying Rida's MySQL driver. Development only.
-- The rida user may create and drop databases, so tests can make their own.
GRANT ALL PRIVILEGES ON *.* TO 'rida'@'%';
FLUSH PRIVILEGES;

USE rida;

CREATE TABLE customers (
  id INT AUTO_INCREMENT PRIMARY KEY,
  email VARCHAR(255) NOT NULL UNIQUE,
  name VARCHAR(100),
  country CHAR(2) NOT NULL DEFAULT 'EE',
  created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE orders (
  id BIGINT AUTO_INCREMENT PRIMARY KEY,
  customer_id INT NOT NULL,
  status ENUM('pending', 'paid', 'shipped', 'refunded') NOT NULL DEFAULT 'pending',
  total DECIMAL(12, 2) NOT NULL,
  note JSON,
  placed_at DATETIME NOT NULL,
  CONSTRAINT orders_customer FOREIGN KEY (customer_id) REFERENCES customers (id),
  INDEX orders_status (status)
);

CREATE VIEW paid_orders AS SELECT id, customer_id, total FROM orders WHERE status = 'paid';

DELIMITER //
CREATE FUNCTION order_count(c INT) RETURNS INT READS SQL DATA
BEGIN
  RETURN (SELECT count(*) FROM orders WHERE customer_id = c);
END//
DELIMITER ;

INSERT INTO customers (email, name, country) VALUES
  ('ann@example.com', 'Ann', 'EE'),
  ('bo@example.com', 'Bo', 'SE'),
  ('cy@example.com', NULL, 'FI');

-- Ten thousand orders, so tables are not trivially small. The numbers
-- come from four digits, so neither MySQL nor MariaDB needs a deeper
-- recursion limit.
INSERT INTO orders (customer_id, status, total, note, placed_at)
WITH RECURSIVE d (i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM d WHERE i < 9),
n (i) AS (SELECT 1 + a.i + 10 * b.i + 100 * c.i + 1000 * e.i FROM d a, d b, d c, d e)
SELECT 1 + i % 3, ELT(1 + i % 4, 'pending', 'paid', 'shipped', 'refunded'), (i % 500) + 0.99,
       IF(i % 10 = 0, JSON_OBJECT('gift', TRUE), NULL), NOW() - INTERVAL i HOUR
FROM n;
