GRANT RELOAD, PROCESS, LOCK TABLES, REPLICATION SLAVE, REPLICATION CLIENT ON *.* TO `xtrabackup`@`%`
GRANT BACKUP_ADMIN,SERVICE_CONNECTION_ADMIN,SYSTEM_VARIABLES_ADMIN ON *.* TO `xtrabackup`@`%`
GRANT EXECUTE ON `mysql`.* TO `xtrabackup`@`%`
GRANT SELECT, INSERT, DELETE ON `mysql`.`component` TO `xtrabackup`@`%`
GRANT SELECT, INSERT, DELETE ON `mysql`.`func` TO `xtrabackup`@`%`
GRANT SELECT ON `performance_schema`.`keyring_component_status` TO `xtrabackup`@`%`
GRANT SELECT ON `performance_schema`.`log_status` TO `xtrabackup`@`%`
GRANT SELECT ON `performance_schema`.`replication_group_members` TO `xtrabackup`@`%`
