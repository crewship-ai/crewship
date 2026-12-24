import { Box3, Line, LoadingManager, Mesh, NeutralToneMapping, PerspectiveCamera, PMREMGenerator, Points, Scene, Sphere, Texture, TextureLoader, Vector3, WebGLRenderer, type Object3D, type WebGLRenderTarget } from "three"
import { OrbitControls } from "three/addons/controls/OrbitControls.js"
import { RoomEnvironment } from "three/addons/environments/RoomEnvironment.js"
import { GLTFLoader } from "three/addons/loaders/GLTFLoader.js"
import { fitView, type EachPoint } from "./model-fit"

export interface ModelScene {
  /** Turns the model by parts of a full turn, to the right and down. */
  turn: (right: number, down: number) => void
  /** Below 1 comes closer. */
  move: (distance: number) => void
  reset: () => void
  dispose: () => void
}

function release(root: Object3D) {
  root.traverse(item => {
    if (!(item instanceof Mesh)) return
    item.geometry.dispose()
    for (const material of [item.material].flat()) {
      for (const value of Object.values(material)) if (value instanceof Texture) value.dispose()
      material.dispose()
    }
  })
}

/**
 * Draws a GLB model into `host`. Everything comes from `bytes`: the server took
 * only a model with no other files, and here every other address is refused once
 * more. Nothing is drawn while nobody moves it. `inPage` leaves a swipe up or
 * down and the wheel to the page around it.
 */
export async function drawModel(host: HTMLElement, bytes: ArrayBuffer, { inPage, signal, onLost }: { inPage: boolean; signal: AbortSignal; onLost: () => void }): Promise<ModelScene> {
  const manager = new LoadingManager()
  manager.setURLModifier(url => url.startsWith("blob:") ? url : "data:,")
  const loader = new GLTFLoader(manager)
  // By itself it would fetch() the pictures inside, which the policy of the page does not allow.
  loader.register(parser => { parser.textureLoader = new TextureLoader(manager); return { name: "CREWSHIP_pictures" } })
  const { scene: model } = await loader.parseAsync(bytes, "")
  const box = new Box3().setFromObject(model), { center, radius } = box.getBoundingSphere(new Sphere())
  if (signal.aborted || !(radius > 0 && Number.isFinite(radius))) {
    release(model)
    throw new Error("nothing to draw")
  }

  const undo: (() => void)[] = [() => release(model)]
  const dispose = () => { for (const step of undo.splice(0).reverse()) step() }
  try {
    const renderer = new WebGLRenderer({ alpha: true, antialias: true })
    const canvas = renderer.domElement
    // Browsers keep only a few contexts, so it is given back at once.
    undo.push(() => { canvas.remove(); renderer.dispose(); renderer.forceContextLoss() })
    renderer.toneMapping = NeutralToneMapping
    renderer.setPixelRatio(Math.min(window.devicePixelRatio, 2))
    const lost = (event: Event) => { event.preventDefault(); onLost() }
    canvas.addEventListener("webglcontextlost", lost)
    undo.push(() => canvas.removeEventListener("webglcontextlost", lost))

    const scene = new Scene(), room = new RoomEnvironment(), light = new PMREMGenerator(renderer)
    const lit: WebGLRenderTarget = light.fromScene(room, 0.04)
    room.dispose(); light.dispose()
    undo.push(() => lit.dispose())
    scene.environment = lit.texture
    // Around the origin, so a model placed by map coordinates does not shake.
    model.position.sub(center)
    scene.add(model)

    const camera = new PerspectiveCamera(35, 1, radius / 200, radius * 60)
    const controls = new OrbitControls(camera, canvas)
    undo.push(() => controls.dispose())
    controls.minDistance = radius / 20
    controls.maxDistance = radius * 12
    if (inPage) { controls.enableZoom = false; controls.enablePan = false; canvas.style.touchAction = "pan-y" }

    let frame = 0
    const draw = () => { frame ||= requestAnimationFrame(() => { frame = 0; renderer.render(scene, camera) }) }
    undo.push(() => cancelAnimationFrame(frame))
    controls.addEventListener("change", draw)

    model.updateMatrixWorld(true)
    const near = new Vector3(0.7, 0.7, 1).normalize(), right = new Vector3(0, 1, 0).cross(near).normalize(), up = near.clone().cross(right)
    const points: EachPoint = visit => model.traverse(item => {
      if (!(item instanceof Mesh || item instanceof Line || item instanceof Points)) return
      const at = item.geometry.getAttribute("position"), point = new Vector3()
      for (let index = 0; index < at.count; index++) {
        point.fromBufferAttribute(at, index).applyMatrix4(item.matrixWorld)
        visit(point.dot(right), point.dot(up), point.dot(near))
      }
    })
    // Until somebody moves it, the model is fitted again when a phone is turned.
    let moved = false
    const touch = () => { moved = true }
    controls.addEventListener("start", touch)
    const place = () => {
      // A little less than the whole angle leaves a margin around.
      const tall = Math.tan(camera.fov * Math.PI / 360) * 0.92
      const view = fitView(points, tall * camera.aspect, tall) ?? { right: 0, up: 0, distance: radius / tall }
      controls.target.set(0, 0, 0).addScaledVector(right, view.right).addScaledVector(up, view.up)
      controls.maxDistance = Math.max(radius * 12, view.distance * 2)
      camera.position.copy(controls.target).addScaledVector(near, view.distance)
      controls.update()
      moved = false
      draw()
    }
    let placed = false
    const fit = () => {
      const { clientWidth: width, clientHeight: height } = host
      if (!width || !height) return
      const turned = camera.aspect !== width / height
      camera.aspect = width / height
      camera.updateProjectionMatrix()
      renderer.setSize(width, height)
      if (!placed || turned && !moved) { placed = true; place() } else draw()
    }
    const resized = new ResizeObserver(fit)
    undo.push(() => resized.disconnect())
    host.append(canvas)
    fit()
    resized.observe(host)
    return {
      turn: (sideways, down) => { touch(); controls.rotateLeft(sideways * 2 * Math.PI); controls.rotateUp(down * 2 * Math.PI) },
      move: distance => { touch(); controls.dollyIn(distance) },
      reset: place, dispose,
    }
  } catch (error) {
    dispose()
    throw error
  }
}
