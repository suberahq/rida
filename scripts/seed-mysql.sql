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

-- Ten thousand orders, so tables are not trivially small.
SET SESSION cte_max_recursion_depth = 10000;
INSERT INTO orders (customer_id, status, total, note, placed_at)
WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10000)
SELECT 1 + i % 3, ELT(1 + i % 4, 'pending', 'paid', 'shipped', 'refunded'), (i % 500) + 0.99,
       IF(i % 10 = 0, JSON_OBJECT('gift', TRUE), NULL), NOW() - INTERVAL i HOUR
FROM n;
