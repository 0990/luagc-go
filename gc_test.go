package luagc

import (
	"strings"
	"testing"
)

// TestCollectKeepsReachableAndReclaimsCycles 演示两个重点：
// 1. 从根集合可达的对象会被保留。
// 2. 即使对象之间互相引用形成环，只要整环都不可达，仍然可以被回收。
//
// 这也是“标记清扫”相比“单纯引用计数”的一个重要优势。
func TestCollectKeepsReachableAndReclaimsCycles(t *testing.T) {
	gc := NewGC()

	// 可达对象图：
	// global -> config -> message
	//   ^                 |
	//   |_________________|
	global := gc.NewTable("global")
	config := gc.NewTable("config")
	message := gc.NewString("message")

	global.AddRef(config)
	config.AddRef(message)
	config.AddRef(global)

	// 不可达环：
	// orphanA -> orphanB -> orphanA
	orphanA := gc.NewTable("orphanA")
	orphanB := gc.NewTable("orphanB")
	orphanA.AddRef(orphanB)
	orphanB.AddRef(orphanA)

	gc.AddRoot(global)
	gc.Collect()

	live := strings.Join(gc.LiveObjectLabels(), ",")
	if strings.Contains(live, "orphanA") || strings.Contains(live, "orphanB") {
		t.Fatalf("不可达环应该被回收，当前存活对象: %s", live)
	}

	if gc.ObjectCount() != 3 {
		t.Fatalf("期望保留 3 个可达对象，实际剩余 %d 个", gc.ObjectCount())
	}

	// 去掉最后一个根之后，即使 global/config 之间还有环，
	// 也不再可达，所以整组对象都应该被回收。
	gc.RemoveRoot(global)
	gc.Collect()

	if gc.ObjectCount() != 0 {
		t.Fatalf("移除根后应全部回收，实际剩余对象: %v", gc.LiveObjectLabels())
	}
}

// TestCollectTraceShowsPhases 演示一次完整 GC 周期里，
// 至少会经过 propagate 和 sweep 两个核心阶段。
func TestCollectTraceShowsPhases(t *testing.T) {
	gc := NewGC()

	root := gc.NewTable("root")
	child := gc.NewTable("child")
	leaf := gc.NewString("leaf")
	trash := gc.NewTable("trash")

	root.AddRef(child)
	child.AddRef(leaf)
	gc.AddRoot(root)

	trace := gc.CollectTrace()
	if len(trace) == 0 {
		t.Fatal("CollectTrace 不应该返回空轨迹")
	}

	var sawPropagate bool
	var sawSweep bool
	for _, step := range trace {
		if step.Phase == PhasePropagate {
			sawPropagate = true
		}
		if step.Phase == PhaseSweep {
			sawSweep = true
		}
	}

	if !sawPropagate || !sawSweep {
		t.Fatalf("期望看到 propagate 和 sweep 阶段，实际轨迹: %#v", trace)
	}

	if gc.ObjectCount() != 3 {
		t.Fatalf("不可达对象 trash 应该被回收，实际剩余对象数: %d", gc.ObjectCount())
	}

	if strings.Contains(strings.Join(gc.LiveObjectLabels(), ","), trash.Name) {
		t.Fatalf("trash 应该已被回收，当前存活对象: %v", gc.LiveObjectLabels())
	}

	if gc.Phase() != PhasePause {
		t.Fatalf("完整回收结束后应回到 pause，实际阶段: %s", gc.Phase())
	}
}

// TestStepAdvancesIncrementally 演示 Step 的“分步推进”特性。
//
// 真实 Lua GC 的一个关键目标就是：不要把所有工作都堆在一次大停顿里，
// 而是把工作拆成很多小步，逐步完成。
func TestStepAdvancesIncrementally(t *testing.T) {
	gc := NewGC()

	root := gc.NewTable("root")
	a := gc.NewTable("a")
	b := gc.NewTable("b")
	c := gc.NewString("c")
	junk := gc.NewTable("junk")

	root.AddRef(a)
	a.AddRef(b)
	b.AddRef(c)
	gc.AddRoot(root)

	// 第一步：从 pause 启动一轮新的 GC。
	step1 := gc.Step()
	if step1.Phase != PhasePropagate {
		t.Fatalf("第一步启动后应进入 propagate，实际阶段: %s", step1.Phase)
	}

	// 继续手动推进，直到这一轮 GC 完成。
	for i := 0; i < 20 && gc.Phase() != PhasePause; i++ {
		gc.Step()
	}

	if gc.Phase() != PhasePause {
		t.Fatal("多次 Step 后，这一轮 GC 应该已经完成")
	}

	if gc.ObjectCount() != 4 {
		t.Fatalf("junk 应该被回收，可达链 root->a->b->c 应该保留，实际对象数: %d", gc.ObjectCount())
	}

	if strings.Contains(strings.Join(gc.LiveObjectLabels(), ","), junk.Name) {
		t.Fatalf("junk 不应存活，当前对象: %v", gc.LiveObjectLabels())
	}
}
