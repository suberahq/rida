-- A small shop for trying Rida's SQL Server driver. Development only.
-- The rida login may create and drop databases, so tests can make their
-- own; its password is too simple for SQL Server's policy, which is off.
CREATE LOGIN rida WITH PASSWORD = 'rida', CHECK_POLICY = OFF;
ALTER SERVER ROLE sysadmin ADD MEMBER rida;
GO
CREATE DATABASE rida;
GO
USE rida;
GO
CREATE SCHEMA sales;
GO
CREATE TABLE dbo.customers (
  id INT IDENTITY PRIMARY KEY,
  email NVARCHAR(255) NOT NULL UNIQUE,
  name NVARCHAR(100),
  country CHAR(2) NOT NULL CONSTRAINT customers_country DEFAULT 'EE',
  created_at DATETIME2(0) NOT NULL CONSTRAINT customers_created DEFAULT SYSUTCDATETIME()
);
CREATE TABLE sales.orders (
  id BIGINT IDENTITY PRIMARY KEY,
  customer_id INT NOT NULL CONSTRAINT orders_customer REFERENCES dbo.customers (id),
  status VARCHAR(10) NOT NULL CONSTRAINT orders_status_default DEFAULT 'pending'
    CONSTRAINT orders_status CHECK (status IN ('pending', 'paid', 'shipped', 'refunded')),
  total DECIMAL(12, 2) NOT NULL,
  note NVARCHAR(MAX),
  placed_at DATETIME2(0) NOT NULL,
  total_with_tax AS CAST(total * 1.22 AS DECIMAL(12, 2))
);
CREATE INDEX orders_status_idx ON sales.orders (status);
GO
CREATE VIEW sales.paid_orders AS SELECT id, customer_id, total FROM sales.orders WHERE status = 'paid';
GO
CREATE FUNCTION dbo.order_count (@customer INT) RETURNS INT AS
BEGIN
  RETURN (SELECT count(*) FROM sales.orders WHERE customer_id = @customer);
END;
GO
CREATE PROCEDURE sales.mark_paid @order BIGINT AS
  UPDATE sales.orders SET status = 'paid' WHERE id = @order;
GO
INSERT INTO dbo.customers (email, name, country) VALUES
  ('ann@example.com', 'Ann', 'EE'),
  ('bo@example.com', 'Bo', 'SE'),
  ('cy@example.com', NULL, 'FI');
WITH n AS (SELECT TOP (10000) ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS i FROM sys.all_objects a CROSS JOIN sys.all_objects b)
INSERT INTO sales.orders (customer_id, status, total, placed_at)
SELECT 1 + i % 3,
  CASE i % 4 WHEN 0 THEN 'pending' WHEN 1 THEN 'paid' WHEN 2 THEN 'shipped' ELSE 'refunded' END,
  CAST(5 + (i * 37) % 500 AS DECIMAL(12, 2)) + 0.5,
  DATEADD(hour, -i, SYSUTCDATETIME())
FROM n;
GO
