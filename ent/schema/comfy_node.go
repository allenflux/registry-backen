package schema

import (
	"bytes"
	"encoding/json"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
	"entgo.io/ent/schema/mixin"
	"github.com/google/uuid"
)

type ComfyNode struct {
	ent.Schema
}

// ComfyNodeObjectInfo preserves integer-valued inputs such as 64-bit seeds
// when loading the schema from PostgreSQL JSONB.
type ComfyNodeObjectInfo map[string]any

func (info *ComfyNodeObjectInfo) UnmarshalJSON(data []byte) error {
	var decoded map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*info = decoded
	return nil
}

func (ComfyNode) Fields() []ent.Field {
	return []ent.Field{
		field.UUID("id", uuid.UUID{}).Default(uuid.New),
		field.String("name").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}),
		field.UUID("node_version_id", uuid.UUID{}),
		field.String("display_name").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
		field.JSON("object_info", ComfyNodeObjectInfo{}).SchemaType(map[string]string{
			dialect.Postgres: "jsonb",
		}).Optional(),
		field.String("category").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
		field.String("description").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
		field.String("input_types").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
		field.Bool("deprecated").Default(false).Optional(),
		field.Bool("experimental").Default(false).Optional(),
		field.JSON("output_is_list", []bool{}).Default([]bool{}).Optional(),
		field.String("return_names").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
		field.String("return_types").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
		field.String("function").SchemaType(map[string]string{
			dialect.Postgres: "text",
		}).Optional(),
	}
}

func (ComfyNode) Mixin() []ent.Mixin {
	return []ent.Mixin{
		mixin.Time{},
	}
}

func (ComfyNode) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("name"),
	}
}

func (ComfyNode) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("versions", NodeVersion.Type).Field("node_version_id").Ref("comfy_nodes").Required().Unique(),
	}
}
