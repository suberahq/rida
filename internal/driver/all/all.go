// Package all links every in-tree driver into the binary. Import it for its
// side effects from the entry point; nothing else should import a driver
// package directly.
package all

import (
	_ "github.com/suberahq/rida/internal/driver/clickhouse"
	_ "github.com/suberahq/rida/internal/driver/mongo"
	_ "github.com/suberahq/rida/internal/driver/mssql"
	_ "github.com/suberahq/rida/internal/driver/mysql"
	_ "github.com/suberahq/rida/internal/driver/postgres"
	_ "github.com/suberahq/rida/internal/driver/redis"
	_ "github.com/suberahq/rida/internal/driver/sqlite"
	_ "github.com/suberahq/rida/internal/driver/weaviate"
)
