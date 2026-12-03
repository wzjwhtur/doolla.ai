-- Run on Trino. SQL Server supplies the counts and Oracle supplies the names.
WITH mes_counts AS (
    SELECT CASE
               WHEN moqty > 0 THEN 'P'
               WHEN moqty = 0 THEN 'Z'
               WHEN moqty < 0 THEN 'N'
               ELSE 'U'
           END AS class_code,
           count(*) AS order_count
    FROM mes.dbo.pro_mo
    GROUP BY 1
)
SELECT m.class_code, d.class_name, m.order_count
FROM mes_counts m
LEFT JOIN oracle.doolla_demo.order_quantity_class d
    ON d.class_code = m.class_code
ORDER BY m.class_code;
