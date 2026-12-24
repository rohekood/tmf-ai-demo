DELETE FROM service_specification_relationships WHERE source_id = 'CFS_HSI' AND target_id = 'RFS_GPON';
DELETE FROM service_specifications WHERE id IN ('CFS_HSI', 'RFS_GPON');
