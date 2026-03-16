package luagc

import (
	"fmt"
	"sort"
)

// 这个包实现的是“教学版 Lua GC”。
//
// 目标：
// 1. 用尽量少的代码，保留 Lua GC 最核心的思想。
// 2. 让代码能够直接运行、调试、单步观察。
// 3. 注释尽量解释“为什么这样做”，方便学习。
//
// 这里刻意省略了 Lua 正式实现中的很多复杂细节，例如：
// - 写屏障（write barrier）
// - 原子阶段（atomic）
// - 分代 GC
// - 弱表
// - finalizer / __gc
// - 不同对象类型的专门扫描逻辑
//
// 但核心流程仍然保留：
// 1. 从根集合开始标记。
// 2. 使用三色标记法遍历对象图。
// 3. 清扫仍然是白色的对象。
//
// 如果你想把它对应到 Lua 的思路，可以粗略理解为：
// - roots        -> 全局表、栈、注册表等 GC root
// - gray queue   -> 灰色链表 / 待扫描对象
// - white object -> 本轮还没被证明“可达”的对象
// - black object -> 已扫描完成的对象
// - sweep        -> 清扫不可达对象

// Color 表示三色标记法中的颜色状态。
type Color uint8

const (
	// White 表示“暂时还没被访问到”。
	// 如果一个对象在整个标记阶段结束后仍然是白色，
	// 就说明它从根集合不可达，可以被回收。
	White Color = iota

	// Gray 表示“已经发现可达，但它的子对象还没扫描完”。
	Gray

	// Black 表示“对象本身已经扫描过，子对象也都处理过了”。
	Black
)

func (c Color) String() string {
	switch c {
	case White:
		return "white"
	case Gray:
		return "gray"
	case Black:
		return "black"
	default:
		return "unknown"
	}
}

// Phase 表示 GC 当前所处阶段。
type Phase uint8

const (
	// PhasePause 表示当前没有正在进行的 GC 周期。
	PhasePause Phase = iota

	// PhasePropagate 表示标记传播阶段。
	// 这个阶段会不断从灰色队列中取出对象，扫描它的引用。
	PhasePropagate

	// PhaseSweep 表示清扫阶段。
	// 这个阶段会把本轮仍然是白色的对象删除。
	PhaseSweep
)

func (p Phase) String() string {
	switch p {
	case PhasePause:
		return "pause"
	case PhasePropagate:
		return "propagate"
	case PhaseSweep:
		return "sweep"
	default:
		return "unknown"
	}
}

// ObjectKind 用来模拟 Lua 中不同类型的可回收对象。
//
// 这里只保留两个最常见、最容易理解的概念：
// - string: 没有子引用
// - table : 可以引用其他对象
//
// 真实 Lua 会有更多类型，比如 closure、proto、thread、userdata 等。
type ObjectKind string

const (
	KindString ObjectKind = "string"
	KindTable  ObjectKind = "table"
)

// GCObject 表示一个被 GC 管理的对象。
//
// 为了方便观察，我们给每个对象都带了：
// - id   : 唯一编号，便于区分同名对象
// - Name : 人类可读名称，便于调试和学习
// - refs : 这个对象指向的其他对象
// - color: 当前 GC 颜色
type GCObject struct {
	id    int
	Kind  ObjectKind
	Name  string
	refs  []*GCObject
	color Color
}

// Label 返回一个便于打印的对象标签。
func (o *GCObject) Label() string {
	if o == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%s:%s#%d", o.Kind, o.Name, o.id)
}

// Color 返回对象当前的颜色。
func (o *GCObject) Color() Color {
	if o == nil {
		return White
	}
	return o.color
}

// Children 返回对象当前引用的子对象快照。
//
// 返回副本而不是原切片，目的是避免外部直接改内部状态，
// 这样示例逻辑更稳定、更容易理解。
func (o *GCObject) Children() []*GCObject {
	if o == nil {
		return nil
	}
	out := make([]*GCObject, len(o.refs))
	copy(out, o.refs)
	return out
}

// AddRef 建立一条“对象引用边”。
//
// 例如 table -> string，或者 table -> table。
// 这对应的是 Lua 里 table/closure/thread 等对象互相引用的关系。
func (o *GCObject) AddRef(child *GCObject) {
	if o == nil || child == nil {
		return
	}
	for _, ref := range o.refs {
		if ref == child {
			return
		}
	}
	o.refs = append(o.refs, child)
}

// RemoveRef 删除一条引用边。
func (o *GCObject) RemoveRef(child *GCObject) {
	if o == nil || child == nil {
		return
	}
	for i, ref := range o.refs {
		if ref == child {
			o.refs = append(o.refs[:i], o.refs[i+1:]...)
			return
		}
	}
}

// StepResult 用来记录一次 Step 的结果。
//
// 这个结构不是 GC 必需的，但对学习很有价值：
// 你可以观察每一步是做了什么，以及 GC 阶段怎样推进。
type StepResult struct {
	Phase          Phase
	Action         string
	ObjectLabel    string
	GrayQueueSize  int
	SweepListSize  int
	LiveObjectSize int
}

// GC 是一个非常简化的 Lua 风格标记清扫收集器。
//
// 重要字段解释：
// - objects   : 当前所有受管对象
// - roots     : 根集合
// - grayQueue : 灰色对象队列，等待扫描
// - sweepList : 清扫阶段要遍历的对象快照
// - phase     : 当前所处阶段
type GC struct {
	nextID    int
	objects   map[*GCObject]struct{}
	roots     map[*GCObject]struct{}
	grayQueue []*GCObject
	sweepList []*GCObject
	phase     Phase
	cycle     int
}

// NewGC 创建一个新的教学版 GC。
func NewGC() *GC {
	return &GC{
		objects: make(map[*GCObject]struct{}),
		roots:   make(map[*GCObject]struct{}),
		phase:   PhasePause,
	}
}

// NewString 创建一个字符串对象。
//
// 这里的 string 只是“不可再引用其他对象”的简单节点。
func (g *GC) NewString(name string) *GCObject {
	return g.newObject(KindString, name)
}

// NewTable 创建一个 table 对象。
//
// table 是最适合演示 GC 图结构的对象，
// 因为它可以引用其他 table 或 string。
func (g *GC) NewTable(name string) *GCObject {
	return g.newObject(KindTable, name)
}

func (g *GC) newObject(kind ObjectKind, name string) *GCObject {
	g.nextID++
	obj := &GCObject{
		id:    g.nextID,
		Kind:  kind,
		Name:  name,
		color: White,
	}
	g.objects[obj] = struct{}{}
	return obj
}

// AddRoot 把一个对象加入根集合。
//
// 在 Lua 里，根集合可以理解为“程序一定还能直接拿到的对象”。
// 例如：
// - 当前栈上的局部变量
// - 全局变量表
// - 注册表
//
// 只要对象还在根集合中，它以及它能到达的对象就不会被回收。
func (g *GC) AddRoot(obj *GCObject) {
	if obj == nil {
		return
	}
	g.roots[obj] = struct{}{}
}

// RemoveRoot 把对象从根集合移除。
//
// 注意：移出根集合不代表“立刻回收”。
// 它只是意味着下次 GC 时，这个对象需要重新证明自己仍然可达。
func (g *GC) RemoveRoot(obj *GCObject) {
	if obj == nil {
		return
	}
	delete(g.roots, obj)
}

// Phase 返回当前 GC 阶段。
func (g *GC) Phase() Phase {
	return g.phase
}

// Cycle 返回已经启动过多少轮 GC。
func (g *GC) Cycle() int {
	return g.cycle
}

// ObjectCount 返回当前仍然存活的对象数。
func (g *GC) ObjectCount() int {
	return len(g.objects)
}

// RootCount 返回根对象数量。
func (g *GC) RootCount() int {
	return len(g.roots)
}

// LiveObjectLabels 返回当前存活对象的标签列表。
//
// 这里排序只是为了让测试和调试输出更稳定。
func (g *GC) LiveObjectLabels() []string {
	labels := make([]string, 0, len(g.objects))
	for obj := range g.objects {
		labels = append(labels, obj.Label())
	}
	sort.Strings(labels)
	return labels
}

// StartCycle 启动一轮新的 GC 周期。
//
// 启动动作非常关键：
// 1. 先把所有对象都看作白色。
// 2. 再从根集合出发，把根染成灰色。
// 3. 然后进入 propagate 阶段，逐步扩散标记。
func (g *GC) StartCycle() StepResult {
	if g.phase != PhasePause {
		return g.snapshot("cycle already running", nil)
	}

	g.cycle++
	g.grayQueue = g.grayQueue[:0]
	g.sweepList = g.sweepList[:0]

	// 每轮开始时，所有对象先“假定不可达”。
	for obj := range g.objects {
		obj.color = White
	}

	// 然后把根对象放进灰色队列，表示“这些对象肯定可达，
	// 但它们内部还没有扫描完”。
	for root := range g.roots {
		g.markGray(root)
	}

	g.phase = PhasePropagate
	return g.snapshot("start cycle", nil)
}

// Step 推进 GC 的一步。
//
// 这是这个示例最核心的函数。它模仿的是“增量 GC”的思想：
// 不一定要一次性做完整轮回收，而是每次前进一步。
//
// 这样在真实语言运行时里，GC 可以分摊成本，减少长时间停顿。
func (g *GC) Step() StepResult {
	switch g.phase {
	case PhasePause:
		return g.StartCycle()

	case PhasePropagate:
		// 如果灰色队列已经空了，说明可达对象都找完了，
		// 可以进入清扫阶段。
		if len(g.grayQueue) == 0 {
			g.sweepList = g.listObjects()
			g.phase = PhaseSweep
			return g.snapshot("switch to sweep", nil)
		}

		// 从灰色队列取出一个对象进行扫描。
		obj := g.grayQueue[0]
		g.grayQueue = g.grayQueue[1:]

		// 扫描当前对象引用到的所有子对象。
		// 如果子对象还是白色，说明它第一次被发现可达，
		// 所以把它染成灰色并加入队列，等待后续继续扫描。
		for _, child := range obj.refs {
			g.markGray(child)
		}

		// 当前对象的子对象都处理完了，它就可以变黑。
		obj.color = Black
		return g.snapshot("scan gray object", obj)

	case PhaseSweep:
		// sweepList 为空，说明这一轮清扫结束，GC 回到 pause。
		if len(g.sweepList) == 0 {
			g.phase = PhasePause
			return g.snapshot("finish cycle", nil)
		}

		// 逐个处理清扫队列里的对象。
		obj := g.sweepList[0]
		g.sweepList = g.sweepList[1:]

		if obj.color == White {
			// 走到清扫阶段仍然是白色，说明整个标记阶段都没有从根到达它。
			// 因此它是垃圾，可以被回收。
			delete(g.objects, obj)
			delete(g.roots, obj)
			return g.snapshot("collect white object", obj)
		}

		// 黑色对象表示“本轮存活”。
		// 这里把它重新刷回白色，是为了给“下一轮 GC”做准备。
		obj.color = White
		return g.snapshot("keep live object", obj)

	default:
		return g.snapshot("unknown phase", nil)
	}
}

// CollectTrace 执行完整一轮 GC，并返回每一步的轨迹。
//
// 对学习非常有帮助：
// 你可以打印返回值，看 GC 是如何一步步从 pause -> propagate -> sweep 的。
func (g *GC) CollectTrace() []StepResult {
	trace := make([]StepResult, 0, len(g.objects)+len(g.roots)+4)

	// 如果当前已经在某轮 GC 中间，就继续跑到结束；
	// 如果当前在 pause，则会由第一步自动启动一轮新的周期。
	started := false
	for {
		step := g.Step()
		trace = append(trace, step)
		started = true

		if started && g.phase == PhasePause {
			return trace
		}
	}
}

// Collect 直接跑完整一轮 GC，不关心中间步骤。
func (g *GC) Collect() {
	_ = g.CollectTrace()
}

func (g *GC) markGray(obj *GCObject) {
	if obj == nil {
		return
	}

	// 只有白色对象需要进入灰色队列。
	// 如果已经是灰色或黑色，说明它已经在本轮被发现过了，
	// 不需要重复入队。
	if obj.color != White {
		return
	}

	obj.color = Gray
	g.grayQueue = append(g.grayQueue, obj)
}

func (g *GC) listObjects() []*GCObject {
	out := make([]*GCObject, 0, len(g.objects))
	for obj := range g.objects {
		out = append(out, obj)
	}

	// 排序不是 GC 逻辑必需，只是为了让测试和输出稳定。
	sort.Slice(out, func(i, j int) bool {
		return out[i].id < out[j].id
	})
	return out
}

func (g *GC) snapshot(action string, obj *GCObject) StepResult {
	label := ""
	if obj != nil {
		label = obj.Label()
	}
	return StepResult{
		Phase:          g.phase,
		Action:         action,
		ObjectLabel:    label,
		GrayQueueSize:  len(g.grayQueue),
		SweepListSize:  len(g.sweepList),
		LiveObjectSize: len(g.objects),
	}
}
