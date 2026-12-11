ALTER TABLE "comfy_nodes"
  ADD COLUMN "display_name" text NULL,
  ADD COLUMN "object_info" jsonb NULL;

CREATE INDEX "comfynode_name" ON "comfy_nodes" ("name");
