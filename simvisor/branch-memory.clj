;; Use with Ableger's dev/run.sh. The guest uses keeps.py from its test suite.
(require '[ableger.gvisor :as m] '[clojure.data.json :as json] '[clojure.java.io :as io]
         '[clojure.java.shell :as shell] '[clojure.string :as str])

(defn ask [{:keys [^java.io.OutputStream in ^java.io.InputStream out]} command]
  (.write in (.getBytes (str command "\n") "UTF-8"))
  (.flush in)
  (let [reply (future (.readLine ^java.io.BufferedReader (io/reader out)))
        line (deref reply 30000 nil)]
    (when-not (and line (re-matches #"\d+( \d+){4}" line))
      (throw (ex-info (str "Invalid reply to " command ": " (pr-str line)) {:command command :reply line})))
    line))

(defn verify [branch expected]
  (let [result (ask branch "sum")]
    (when-not (= expected result)
      (throw (ex-info "Branch contents differ" {:expected expected :actual result})))))

(defn restore-stats [rt live]
  (let [{:keys [exit out]} (shell/sh (:runsc rt) "--root" (str (:state rt)) "--ignore-cgroups"
                                    "events" "--stats" (:id live))]
    (when-not (zero? exit) (throw (ex-info "Cannot read sandbox events" {:exit exit})))
    (get-in (json/read-str out) ["data" "restore"])))

(defn check-boot [rt live]
  (when (restore-stats rt live)
    (throw (ex-info "Unexpected restore counters on initial boot" {}))))

(defn check-stats [rt copy shared?]
  (let [stats (restore-stats rt copy)]
    (doseq [k ["loaded_bytes" "waits" "wait_ns" "views" "view_bytes" "revoked_views" "revocation_failures"]]
      (when-not (nat-int? (get stats k))
        (throw (ex-info "Missing or invalid restore counter" {:counter k}))))
    (when-not (and (zero? (stats "revocation_failures"))
                   (= shared? (pos? (stats "views")) (pos? (stats "revoked_views"))))
      (throw (ex-info "Unexpected checkpoint views" {:stats stats})))))

(defn sample [rt phase n]
  (Thread/sleep 100)
  (println phase n "live sandboxes"
           (:held (m/usage rt "trial")) "bytes held"
           (str/trim (slurp (io/file (System/getenv "CGROUP") "memory.current"))) "bytes charged"))

(defn image [rt machine name]
  (io/file (:machines rt) (:id machine) "image" name))

(defn image-size [rt machine]
  (let [size (.length (image rt machine "pages.img"))]
    (when (zero? size)
      (throw (ex-info "Missing or empty pages.img" {:machine (:id machine)})))
    size))

(defn check-increment [rt parent snapshot]
  (let [size (image-size rt snapshot)]
    (when-not (and (< size (image-size rt parent))
                   (java.nio.file.Files/isSameFile
                    (.toPath (image rt parent "pages.img"))
                    (.toPath (image rt snapshot "base_0.img"))))
      (throw (ex-info "Expected incremental pages" {:size size})))
    (println "child image bytes" size)))

(defn verify-restore [rt machine expected]
  (let [copy (m/continue-live! rt machine)]
    (try (verify copy expected) (finally (m/end! rt copy)))))

(defn trial [rt guest mounts shared?]
  (let [live (m/start-live! rt {:rootfs "/" :command ["python3" guest]
                                :account "trial" :reseed :same
                                :env {"MB" 64 "PYTHONDONTWRITEBYTECODE" 1}
                                :mounts mounts})
        copies (atom [])]
    (try
      (let [initial (ask live "sum")
            root (m/freeze-live! rt live)]
        (println "base image bytes" (image-size rt root))
        (sample rt "root" 1)
        (dotimes [i 4]
          (let [branch (m/continue-live! rt root)]
            (swap! copies conj branch)
            (verify branch initial)
            (sample rt "read" (+ 2 i))))
        (let [siblings @copies
              changed (mapv (fn [branch seed]
                              (verify branch initial)
                              (ask branch (str "change " seed)))
                            siblings (range 1 5))]
          (when-not (= 5 (count (set (conj changed initial))))
            (throw (ex-info "Expected distinct branches" {})))
          (verify live initial)
          (sample rt "written" 5)
          (check-boot rt live)
          (when (:incremental? rt) (check-stats rt (first siblings) shared?))
          (doseq [[branch expected] (map vector siblings changed)]
            (verify branch expected)
            (let [snapshot (m/freeze-live! rt branch)]
              (if (:incremental? rt)
                (check-increment rt root snapshot)
                (println "child image bytes" (image-size rt snapshot)))
              (verify-restore rt snapshot expected)))
          (verify-restore rt root initial)
          (verify live initial)
          (println "branch checks passed")))
      (finally
        (doseq [copy @copies] (m/end! rt copy))
        (m/end! rt live)))))

(defn compare-step [branch seed expected]
  (let [actual (ask branch seed)]
    (when-not (= expected actual)
      (throw (ex-info "Sequence differs from Linux"
                      {:seed seed :expected expected :actual actual})))))

(defn reference [guest seed]
  (let [commands [0 seed 0 (+ 100 seed) 0]
        {:keys [exit out err]} (shell/sh "python3" guest :in (str (str/join "\n" commands) "\n"))
        expected (str/split-lines out)]
    (when-not (and (zero? exit) (= (count commands) (count expected)))
      (throw (ex-info "Invalid Linux reference" {:seed seed :error err :output out})))
    expected))

(defn with-snapshot [rt live f]
  (let [snapshot (m/freeze-live! rt live)]
    (try (f snapshot) (finally (m/discard! rt snapshot)))))

(defn check-descendant [rt branch seed expected shared?]
  (with-snapshot
    rt branch
    (fn [snapshot]
      (let [child (m/continue-live! rt snapshot)]
        (try
          (compare-step child 0 (expected 2))
          (compare-step child (+ 100 seed) (expected 3))
          (compare-step child 0 (expected 4))
          (check-stats rt child shared?)
          (compare-step branch 0 (expected 2))
          (finally (m/end! rt child)))))))

(defn sequence-trial [rt seeds shared?]
  (let [guest "/simvisor/alias-sequence.py"
        live (m/start-live! rt {:rootfs "/" :command ["python3" guest]
                                :account "trial" :reseed :same
                                :mounts {"/simvisor" "/simvisor"}})]
    (try
      (let [initial (ask live 0)]
        (check-boot rt live)
        (with-snapshot
          rt live
          (fn [root]
            (doseq [seed seeds]
              (let [expected (reference guest seed)
                    branch (m/continue-live! rt root)]
                (try
                  (compare-step branch 0 (expected 0))
                  (compare-step branch seed (expected 1))
                  (check-stats rt branch shared?)
                  (check-descendant rt branch seed expected shared?)
                  (compare-step live 0 initial)
                  (finally (m/end! rt branch))))
              (println "alias sequence passed" seed)))))
      (finally (m/end! rt live)))))

(let [mode (System/getenv "COMPARE_SHARED")
      local-flag "--experimental-shared-checkpoint-views=local"
      rt (m/open-runtime {:runsc (System/getenv "RUNSC") :store "/tmp/branches"
                          :cgroup (System/getenv "CGROUP") :incremental? (not= mode "full")
                          :flags (cond-> ["--ignore-cgroups" "--platform=systrap"]
                                   (= mode "local") (conj local-flag))})]
  (try
    (case mode
      ("full" "local" "adaptive")
      (trial rt "/simvisor/shared-memory.py" {"/simvisor" "/simvisor"} (= mode "adaptive"))

      nil
      (do
        (trial rt "/test/keeps.py" {(str (System/getProperty "user.dir") "/test/ableger") "/test"} false)
        (when (System/getenv "CHECK_SHARED_VIEWS")
          (trial rt "/simvisor/shared-memory.py" {"/simvisor" "/simvisor"} true)
          (println "Checking shared aliases with the default policy")
          (sequence-trial rt [1 2 3 4] true)
          (println "Checking shared aliases with checkpoint views disabled")
          (sequence-trial (update rt :flags conj local-flag) [1 2 3 4] false))))
    (finally (m/close-runtime! rt) (shutdown-agents))))
