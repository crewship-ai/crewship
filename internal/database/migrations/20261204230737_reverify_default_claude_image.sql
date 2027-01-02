-- Defaulted crews pick up the pinned feature at read time. Retire only the
-- old Claude policy assertion so normal provisioning requalifies their images.
-- Cached images, runtime settings and non-Claude requirements stay intact.
UPDATE crews
SET cached_requirements = json_remove(cached_requirements, '$.adapterReleasePolicy.claude')
WHERE deleted_at IS NULL
  AND (devcontainer_config IS NULL OR trim(devcontainer_config,
    char(9,10,11,12,13,32,133,160,5760,8192,8193,8194,8195,8196,8197,8198,8199,8200,8201,8202,8232,8233,8239,8287,12288)) = '')
  AND CASE WHEN json_valid(cached_requirements)
    THEN json_type(cached_requirements, '$.adapterReleasePolicy.claude') = 'text'
    ELSE 0 END;
