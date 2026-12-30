package workflow_test

import (
	"os"
	"path/filepath"
	"testing"

	"starcomfyctl/internal/apperr"
	"starcomfyctl/internal/catalog"
	"starcomfyctl/internal/workflow"
)

func TestBuiltinsAnd16Routes(t *testing.T) {
	cat, err := catalog.LoadBuiltins()
	if err != nil {
		t.Fatalf("LoadBuiltins failed: %v", err)
	}

	all, err := cat.LoadAll("")
	if err != nil {
		t.Fatalf("LoadAll failed: %v", err)
	}
	if len(all) != 12 {
		t.Fatalf("expected 12 built-in workflows, got %d", len(all))
	}

	type routeCase struct {
		action string
		model  string
		images int
		base   string
	}
	cases := []routeCase{
		{"generate", "krea2", 0, "krea2_gen"},
		{"generate", "krea2", 1, "krea2_style"},
		{"generate", "krea2", 2, "krea2_style"},
		{"generate", "krea2", 3, "krea2_style"},
		{"generate", "flux", 0, "flux_gen"},
		{"edit", "qwen", 1, "qwen_edit"},
		{"video", "wan22", 0, "wan22_t2v"},
		{"video", "wan22", 1, "wan22_i2v"},
	}

	for _, gpu := range []string{"l4", "a100"} {
		for _, tc := range cases {
			spec, rErr := cat.Route(tc.action, tc.model, tc.images, gpu)
			if rErr != nil {
				t.Fatalf("Route(%s,%s,%d,%s) failed: %v", tc.action, tc.model, tc.images, gpu, rErr)
			}
			want := tc.base + "_" + gpu
			if spec.Name != want {
				t.Fatalf("expected %s, got %s", want, spec.Name)
			}
		}
	}
}

func TestKreaStyleMultiImageOrderAndNegativeRejected(t *testing.T) {
	cat, err := catalog.LoadBuiltins()
	if err != nil {
		t.Fatalf("LoadBuiltins: %v", err)
	}
	spec, ok := cat.Builtin("krea2_style_l4")
	if !ok {
		t.Fatal("missing krea2_style_l4")
	}
	if spec.SupportsNegative {
		t.Fatal("krea2_style_l4 must not support negative prompt")
	}

	seed := int64(0)
	_, err = spec.InstantiateGraph(workflow.InjectParams{
		Prompt:      "test",
		HasNegative: true,
		Negative:    "bad",
		Seed:        &seed,
		ImageRefs:   []string{"first.png"},
	})
	if ae := apperr.As(err); ae == nil || ae.Code != apperr.CodeUnsupportedCapability || ae.ExitCode != 4 {
		t.Fatalf("expected UNSUPPORTED_CAPABILITY (exit 4) for Krea negative, got %v", err)
	}

	refs := []string{"ink_1.png", "sub/light_2.png", "tex_3.png"}
	graph, err := spec.InstantiateGraph(workflow.InjectParams{
		Prompt:    "山脊骑兵",
		Seed:      &seed,
		ImageRefs: refs,
	})
	if err != nil {
		t.Fatalf("InstantiateGraph 3 images failed: %v", err)
	}

	n7 := graph["7"].(map[string]any)["inputs"].(map[string]any)
	if n7["image"] != "ink_1.png" {
		t.Fatalf("expected image1=ink_1.png, got %v", n7["image"])
	}
	n8 := graph["8"].(map[string]any)["inputs"].(map[string]any)
	if n8["prompt"] != "山脊骑兵" {
		t.Fatalf("expected prompt injected, got %v", n8["prompt"])
	}
	link2 := n8["image2"].([]any)
	link3 := n8["image3"].([]any)
	img2Node := graph[link2[0].(string)].(map[string]any)["inputs"].(map[string]any)
	img3Node := graph[link3[0].(string)].(map[string]any)["inputs"].(map[string]any)
	if img2Node["image"] != "sub/light_2.png" || img3Node["image"] != "tex_3.png" {
		t.Fatalf("multi-image order mismatch: img2=%v img3=%v", img2Node["image"], img3Node["image"])
	}
}

func TestWanA100SecondStageKeepsAddNoiseDisabled(t *testing.T) {
	cat, err := catalog.LoadBuiltins()
	if err != nil {
		t.Fatalf("LoadBuiltins: %v", err)
	}
	for _, name := range []string{"wan22_t2v_a100", "wan22_i2v_a100"} {
		spec, ok := cat.Builtin(name)
		if !ok {
			t.Fatalf("missing %s", name)
		}
		if len(spec.SeedTargets) != 1 {
			t.Fatalf("%s expected exactly 1 active seed target, got %v", name, spec.SeedTargets)
		}
		seed := int64(9007199254740991)
		var refs []string
		if spec.MinImages == 1 {
			refs = []string{"hero.png"}
		}
		graph, err := spec.InstantiateGraph(workflow.InjectParams{
			Prompt:    "薄雾升起",
			Seed:      &seed,
			ImageRefs: refs,
		})
		if err != nil {
			t.Fatalf("%s InstantiateGraph: %v", name, err)
		}

		firstID := spec.SeedTargets[0].NodeID
		secondID := "11"
		if name == "wan22_i2v_a100" {
			secondID = "12"
		}
		firstIn := graph[firstID].(map[string]any)["inputs"].(map[string]any)
		secondIn := graph[secondID].(map[string]any)["inputs"].(map[string]any)

		if firstIn["noise_seed"] != seed {
			t.Fatalf("%s stage 1 seed not injected: %v", name, firstIn["noise_seed"])
		}
		if secondIn["add_noise"] != "disable" {
			t.Fatalf("%s stage 2 add_noise must stay disable, got %v", name, secondIn["add_noise"])
		}
		if secondIn["noise_seed"] == seed {
			t.Fatalf("%s stage 2 disabled noise_seed must NOT be overwritten!", name)
		}
	}
}

func TestInvalidGraphsAndCustomCollision(t *testing.T) {
	// 1. Canvas JSON with "nodes" array must be rejected
	canvas := []byte(`{"nodes":[{"id":1,"type":"KSampler"}],"links":[]}`)
	if _, err := workflow.ParseAndAnalyze(canvas, workflow.ParseOptions{Name: "canvas_wf", Action: "submit", Model: "custom", GPU: "any"}); err == nil {
		t.Fatal("expected canvas JSON to be rejected")
	}

	// 2. Cyclic graph must be rejected
	cycle := []byte(`{
		"1":{"class_type":"CLIPTextEncode","_meta":{"title":"PROMPT"},"inputs":{"text":"hi","clip":["2",0]}},
		"2":{"class_type":"SaveImage","inputs":{"images":["1",0],"filename_prefix":"x"}}
	}`)
	if _, err := workflow.ParseAndAnalyze(cycle, workflow.ParseOptions{Name: "cycle_wf", Action: "submit", Model: "custom", GPU: "any"}); err == nil {
		t.Fatal("expected cyclic graph to be rejected")
	}

	// 3. Missing SaveImage/SaveVideo output node (PreviewImage alone is rejected)
	noSave := []byte(`{
		"1":{"class_type":"CLIPTextEncode","_meta":{"title":"PROMPT"},"inputs":{"text":"hi"}},
		"2":{"class_type":"PreviewImage","inputs":{"images":["1",0]}}
	}`)
	if _, err := workflow.ParseAndAnalyze(noSave, workflow.ParseOptions{Name: "preview_only", Action: "submit", Model: "custom", GPU: "any"}); err == nil {
		t.Fatal("expected PreviewImage-only graph to be rejected")
	}

	// 4. Custom workflow colliding with built-in name must be rejected
	cat, _ := catalog.LoadBuiltins()
	tmpDir := t.TempDir()
	validCustom := []byte(`{
		"1":{"class_type":"CLIPTextEncode","_meta":{"title":"PROMPT"},"inputs":{"text":""}},
		"2":{"class_type":"SaveImage","inputs":{"images":["1",0],"filename_prefix":"c"}}
	}`)
	if err := os.WriteFile(filepath.Join(tmpDir, "krea2_gen_l4.json"), validCustom, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Lookup(tmpDir, "krea2_gen_l4"); apperr.As(err) == nil || apperr.As(err).Code != apperr.CodeWorkflowInvalid {
		t.Fatalf("expected WORKFLOW_INVALID on built-in name collision, got %v", err)
	}
	if _, err := cat.LoadAll(tmpDir); apperr.As(err) == nil || apperr.As(err).Code != apperr.CodeWorkflowInvalid {
		t.Fatalf("expected LoadAll WORKFLOW_INVALID on collision, got %v", err)
	}
}
