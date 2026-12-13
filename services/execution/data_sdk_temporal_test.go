package execution

import (
	"context"
	"testing"
	"time"
)

func TestDockerDataSDKTemporalIntervals(t *testing.T) {
	sources := map[string]string{
		"python": `def main(inputs, ctx):
    ctx.data.create_link(inputs["schema"], {"id":inputs["id"]}, {"id":inputs["id"]}, "edge", {"validFrom":"2026-12-13T08:00:00.123456+08:00", "validTo":"2027-01-01T00:00:00Z"})
    return {"完成":True}`,
		"javascript": `function main(inputs,ctx) {ctx.data.create_link(inputs.schema,{id:inputs.id},{id:inputs.id},'edge',{validFrom:'2026-12-13T08:00:00.123456+08:00',validTo:'2027-01-01T00:00:00Z'});return {完成:true};}`,
		"go": `package main
func Main(inputs map[string]any,ctx *OntologyContext) map[string]any { ctx.Data.CreateLink(inputs["schema"].(string),OntologyLinkEndpoint{ID:inputs["id"].(string)},OntologyLinkEndpoint{ID:inputs["id"].(string)},"edge",OntologyLinkValidity{ValidFrom:"2026-12-13T08:00:00.123456+08:00",ValidTo:"2027-01-01T00:00:00Z"});return map[string]any{"完成":true} }`,
	}
	for language, source := range sources {
		t.Run(language, func(t *testing.T) {
			runner, image := dockerLanguage(t, language)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			result, err := runner.RunWithData(ctx, sdkRuntime(language, source), sdkInput(), image)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Links) != 1 || result.Links[0].ValidFrom != "2026-12-13T08:00:00.123456+08:00" || result.Links[0].ValidTo != "2027-01-01T00:00:00Z" {
				t.Fatalf("SDK changed interval: %+v", result.Links)
			}
		})
	}
}
